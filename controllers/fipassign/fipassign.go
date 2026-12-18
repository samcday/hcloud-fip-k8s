package fipassign

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/samcday/hcloud-fip-k8s/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/flowcontrol"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/hetznercloud/hcloud-go/hcloud"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;patch

var log = logf.Log.WithName("fipassign")

type Reconciler struct {
	client.Client
	v1alpha1.Config
	HCloud *hcloud.Client

	nodeSelector labels.Selector

	// Writing to this channel "wakes up" the floating IP reconciler loop for an iteration.
	// It's written to whenever a Node in the cluster changes in an interesting way, and on a regular basis to detect
	// changes in hcloud API.
	work chan int
	// Outbound API calls to hcloud API are rate limited.
	limit    flowcontrol.RateLimiter
	recorder record.EventRecorder
}

// defaultInterval is how often the hcloud API is polled when floatingIP.interval is not set.
const defaultInterval = 15 * time.Second

// nodeChanged drops Node updates that cannot change a floating IP assignment. Without it, every kubelet status
// update triggers a call to the hcloud API.
var nodeChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldNode, ok := e.ObjectOld.(*corev1.Node)
		newNode, ok2 := e.ObjectNew.(*corev1.Node)
		if !ok || !ok2 {
			return true
		}
		return oldNode.Spec.Unschedulable != newNode.Spec.Unschedulable ||
			oldNode.Spec.ProviderID != newNode.Spec.ProviderID ||
			nodeReady(oldNode) != nodeReady(newNode) ||
			!reflect.DeepEqual(oldNode.Labels, newNode.Labels)
	},
}

func nodeReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// usable reports whether a Node may hold a floating IP.
func usable(node *corev1.Node) bool {
	return !node.Spec.Unschedulable && nodeReady(node)
}

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	r.trigger()
	return reconcile.Result{}, nil
}

// trigger wakes up the floating IP loop. Requests made while a pass is running collapse into one follow-up pass,
// so a burst of Node events (e.g. on startup) costs at most two calls to the hcloud API.
func (r *Reconciler) trigger() {
	select {
	case r.work <- 0:
	default:
	}
}

func (r *Reconciler) reconcileFloatingIPs(ctx context.Context) error {
	fips, err := r.getFloatingIPs(ctx)
	if err != nil {
		return err
	}

	// Nodes chosen in this pass. The cache lags behind our own label patches, so later IPs must not pick them again.
	taken := map[string]bool{}
	var errs []error
	for _, fip := range fips {
		if fip.Type != hcloud.FloatingIPTypeIPv4 {
			// ponytail: IPv6 is skipped, its address is not a valid label value. Supporting it needs an encoding
			// for the label and a setup Job that picks an address from the /64.
			log.V(1).Info("skipping non-IPv4 floating IP", "ip", fip.IP.String())
			continue
		}
		// One broken floating IP must not block the others.
		if err := r.reconcileFloatingIP(ctx, fip, taken); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", fip.IP.String(), err))
		}
	}
	return utilerrors.NewAggregate(errs)
}

func (r *Reconciler) reconcileFloatingIP(ctx context.Context, fip *hcloud.FloatingIP, taken map[string]bool) error {
	addr := fip.IP.String()
	var chosenNode *corev1.Node
	// The floating IP is automatically assumed to need assignment, if it's not already assigned.
	needsAssign := fip.Server == nil
	if fip.Server != nil {
		node, err := r.nodeForServer(ctx, fip.Server.ID)
		if err != nil {
			return err
		}
		// A Node outside the node selector is treated like any other hcloud server: the assignment is left alone.
		if node != nil && (r.nodeSelector == nil || r.nodeSelector.Matches(labels.Set(node.Labels))) {
			val, hasLabel := node.Labels[r.FloatingIP.Label]
			if !usable(node) || (hasLabel && val != addr) || (!hasLabel && taken[node.Name]) {
				// Node is cordoned, not Ready, or holds a different IP. We should reassign the floating IP elsewhere.
				needsAssign = true
			} else if !hasLabel {
				// Node doesn't have the label, but should.
				chosenNode = node
			}
		}
	}
	// If this floating IP needs to be reassigned, and we don't already have a chosen Node, then we search for one.
	if needsAssign && chosenNode == nil {
		log.V(1).Info("searching for candidates for floating IP assignment", "ip", addr)
		var nodes corev1.NodeList
		var opts []client.ListOption
		if r.nodeSelector != nil {
			opts = append(opts, client.MatchingLabelsSelector{Selector: r.nodeSelector})
		}
		if err := r.List(ctx, &nodes, opts...); err != nil {
			return err
		}
		var candidates []*corev1.Node
		for idx := range nodes.Items {
			node := &nodes.Items[idx]
			if !usable(node) || taken[node.Name] {
				continue
			}
			if node.Labels[r.FloatingIP.Label] == addr {
				// We've found a usable Node that is already requesting this floating IP. Automatic winner.
				chosenNode = node
				break
			}
			if _, ok := node.Labels[r.FloatingIP.Label]; !ok {
				if _, err := getNodeServerID(node); err != nil {
					continue
				}
				// This Node doesn't already have a label, it's a candidate.
				log.V(1).Info("found candidate", "ip", addr, "node", node.Name)
				candidates = append(candidates, node)
			}
		}
		if chosenNode == nil && len(candidates) > 0 {
			// If there's multiple candidates, just pick the first one arbitrarily.
			chosenNode = candidates[0]
		}
		if chosenNode == nil {
			log.Info("no Nodes found for floating IP assignment", "ip", addr)
		}
	}
	if chosenNode == nil {
		return nil
	}
	taken[chosenNode.Name] = true
	if needsAssign {
		// Floating IP needs reassignment, and a suitable Node for assignment was found. Do assignment now.
		if err := r.assignFloatingIP(ctx, chosenNode, fip); err != nil {
			return err
		}
	}
	// Make sure chosen Node has the label.
	if _, ok := chosenNode.Labels[r.FloatingIP.Label]; !ok {
		if err := r.setNodeLabel(ctx, chosenNode, addr); err != nil {
			return err
		}
	}

	// Make sure no other Node has the label.
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes, client.MatchingLabels{r.FloatingIP.Label: addr}); err != nil {
		return err
	}
	for idx := range nodes.Items {
		node := &nodes.Items[idx]
		if node.Name == chosenNode.Name {
			continue
		}
		if r.nodeSelector != nil && !r.nodeSelector.Matches(labels.Set(node.Labels)) {
			continue
		}
		if err := r.setNodeLabel(ctx, node, ""); err != nil {
			return err
		}
	}
	return nil
}

// nodeForServer returns the Node backed by the given hcloud server, or nil if there is none in this cluster.
func (r *Reconciler) nodeForServer(ctx context.Context, serverID int) (*corev1.Node, error) {
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes, client.MatchingFields{"spec.hcloudID": strconv.Itoa(serverID)}); err != nil {
		return nil, err
	}
	for idx := range nodes.Items {
		// The index already guarantees the match. Checking again keeps this correct with clients that ignore field
		// selectors, such as the fake client in tests.
		if id, _ := getNodeServerID(&nodes.Items[idx]); id == serverID {
			return &nodes.Items[idx], nil
		}
	}
	return nil, nil
}

func (r *Reconciler) setNodeLabel(ctx context.Context, node *corev1.Node, fip string) error {
	patch := client.MergeFrom(node.DeepCopy())
	if fip != "" {
		log.Info("updating Node label", "node", node.Name, "label", r.Config.FloatingIP.Label, "value", fip)
		if node.Labels == nil {
			node.Labels = map[string]string{}
		}
		node.Labels[r.FloatingIP.Label] = fip
	} else {
		log.Info("removing Node label", "node", node.Name, "label", r.Config.FloatingIP.Label)
		delete(node.Labels, r.Config.FloatingIP.Label)
	}
	return r.Patch(ctx, node, patch)
}

func (r *Reconciler) getFloatingIPs(ctx context.Context) ([]*hcloud.FloatingIP, error) {
	if err := r.limit.Wait(ctx); err != nil {
		return nil, err
	}
	fips, err := r.HCloud.FloatingIP.AllWithOpts(ctx,
		hcloud.FloatingIPListOpts{ListOpts: hcloud.ListOpts{LabelSelector: r.FloatingIP.Selector}})
	if err != nil {
		log.Error(err, "error listing floating IPs")
		return nil, err
	}
	log.V(1).Info("refreshed floating IP list", "selector", r.FloatingIP.Selector, "count", len(fips))
	return fips, nil
}

func (r *Reconciler) assignFloatingIP(ctx context.Context, node *corev1.Node, fip *hcloud.FloatingIP) error {
	serverID, err := getNodeServerID(node)
	if err != nil {
		return err
	}

	if err := r.limit.Wait(ctx); err != nil {
		return err
	}
	action, _, err := r.HCloud.FloatingIP.Assign(ctx, fip, &hcloud.Server{ID: serverID})
	err = r.waitForAction(ctx, action, err)
	if err != nil {
		return fmt.Errorf("error assigning floating IP: %w", err)
	}

	addr := fip.IP.String()
	log.Info("assigned floating IP to node", "floating-ip", addr, "node", node.Name)
	r.recorder.Eventf(node, corev1.EventTypeNormal, "FloatingIPAssigned", "%s assigned to Node", addr)
	return nil
}

func (r *Reconciler) waitForAction(ctx context.Context, action *hcloud.Action, err error) error {
	if err == nil {
		_, errCh := r.HCloud.Action.WatchProgress(ctx, action)
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case err = <-errCh:
		}
	}
	return err
}

// SetupWithManager sets up the controller with the Manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.work = make(chan int, 1)
	r.limit = flowcontrol.NewTokenBucketRateLimiter(1, 3)
	r.recorder = mgr.GetEventRecorderFor("fipassign")

	if r.FloatingIP.Selector == "" {
		return errors.New("floating IP selector not specified, refusing to start")
	} else {
		log.Info("watching floating IPs with selector", "selector", r.FloatingIP.Selector)
	}
	if r.FloatingIP.Label == "" {
		return errors.New("floating IP label not specified, refusing to start")
	}

	if r.FloatingIP.NodeSelector != nil {
		log.Info("watching Nodes with selector", "selector", metav1.FormatLabelSelector(r.FloatingIP.NodeSelector))
		var err error
		r.nodeSelector, err = metav1.LabelSelectorAsSelector(r.FloatingIP.NodeSelector)
		if err != nil {
			return err
		}
	}

	// Init the reconciliation loop for hcloud floating IPs.
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		for {
			select {
			case <-r.work:
			case <-ctx.Done():
				return nil
			}
			err := r.reconcileFloatingIPs(ctx)
			if err != nil {
				log.Error(err, "error reconciling floating IPs")
			}
		}
	})); err != nil {
		return err
	}
	// This pumps the floating IP reconcile loop on a regular basis.
	interval := defaultInterval
	if r.FloatingIP.Interval > 0 {
		interval = time.Duration(r.FloatingIP.Interval) * time.Second
	}
	log.Info("polling floating IPs", "interval", interval.String())
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		wait.JitterUntilWithContext(ctx, func(ctx context.Context) {
			r.trigger()
		}, interval, 0.5, true)
		return nil
	})); err != nil {
		return err
	}

	// Index Nodes by their parsed providerID (set by hccm), so we can conveniently lookup cached Nodes by server ID.
	err := mgr.GetFieldIndexer().IndexField(context.Background(), &corev1.Node{}, "spec.hcloudID", func(object client.Object) []string {
		if serverID, err := getNodeServerID(object.(*corev1.Node)); serverID != 0 {
			return []string{strconv.Itoa(serverID)}
		} else if err != nil {
			log.Error(err, "failed to index hcloudID", "node", object.GetName())
		}
		return []string{}
	})
	if err != nil {
		return err
	}

	return ctrl.
		NewControllerManagedBy(mgr).
		For(&corev1.Node{}, builder.WithPredicates(nodeChanged)).
		Complete(r)
}

// getNodeServerID returns the int server ID for a Node, or err if no valid ID could be determined.
// The Node's spec.providerID field is checked, it is set by hcloud-cloud-controller-manager.
func getNodeServerID(node *corev1.Node) (int, error) {
	if strings.HasPrefix(node.Spec.ProviderID, "hcloud://") {
		str := strings.TrimPrefix(node.Spec.ProviderID, "hcloud://")
		if str != "" {
			if id, err := strconv.Atoi(str); err == nil {
				return id, nil
			}
		}
	}
	return 0, fmt.Errorf("node %s has invalid hcloud provider ID", node.Name)
}
