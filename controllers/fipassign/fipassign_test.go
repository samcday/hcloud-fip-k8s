package fipassign

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hetznercloud/hcloud-go/hcloud"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/flowcontrol"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestNodeChanged(t *testing.T) {
	node := func(mutate func(*corev1.Node)) *corev1.Node {
		n := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "n", Labels: map[string]string{"a": "b"}},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			}},
		}
		if mutate != nil {
			mutate(n)
		}
		return n
	}
	cases := map[string]struct {
		mutate func(*corev1.Node)
		want   bool
	}{
		"heartbeat":     {func(n *corev1.Node) { n.Status.Conditions[0].LastHeartbeatTime = metav1.Now() }, false},
		"annotation":    {func(n *corev1.Node) { n.Annotations = map[string]string{"x": "y"} }, false},
		"label":         {func(n *corev1.Node) { n.Labels["c"] = "d" }, true},
		"unschedulable": {func(n *corev1.Node) { n.Spec.Unschedulable = true }, true},
		"not ready":     {func(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionUnknown }, true},
		"provider id":   {func(n *corev1.Node) { n.Spec.ProviderID = "hcloud://1" }, true},
	}
	for name, c := range cases {
		got := nodeChanged.Update(event.UpdateEvent{ObjectOld: node(nil), ObjectNew: node(c.mutate)})
		if got != c.want {
			t.Errorf("%s: got %v, want %v", name, got, c.want)
		}
	}
}

// fakeHCloud is a minimal hcloud API: it lists floating IPs one per page and records assignments.
type fakeHCloud struct {
	fips    []map[string]interface{}
	assigns map[string]int // floating IP ID -> server ID
}

func (f *fakeHCloud) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	action := map[string]interface{}{"action": map[string]interface{}{"id": 1, "status": "success", "progress": 100}}
	w.Header().Set("Content-Type", "application/json") // hcloud-go only reads pagination from JSON responses
	switch {
	case req.URL.Path == "/floating_ips":
		page, _ := strconv.Atoi(req.URL.Query().Get("page"))
		if page < 1 {
			page = 1
		}
		pagination := map[string]interface{}{"page": page, "last_page": len(f.fips)}
		if page < len(f.fips) {
			pagination["next_page"] = page + 1
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"floating_ips": f.fips[page-1 : page],
			"meta":         map[string]interface{}{"pagination": pagination},
		})
	case strings.HasSuffix(req.URL.Path, "/actions/assign"):
		var body struct{ Server int }
		json.NewDecoder(req.Body).Decode(&body)
		f.assigns[strings.Split(req.URL.Path, "/")[2]] = body.Server
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(action)
	case req.URL.Path == "/actions/1":
		json.NewEncoder(w).Encode(action)
	default:
		http.NotFound(w, req)
	}
}

func TestReconcileFloatingIPs(t *testing.T) {
	const label = "fip"
	node := func(name string, serverID int, ready bool, fip string) *corev1.Node {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		n := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}},
			Spec:       corev1.NodeSpec{ProviderID: "hcloud://" + strconv.Itoa(serverID)},
			Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}},
		}
		if fip != "" {
			n.Labels[label] = fip
		}
		return n
	}
	cordoned := func(n *corev1.Node) *corev1.Node {
		n.Spec.Unschedulable = true
		return n
	}
	fip := func(id int, ip, typ string, server interface{}) map[string]interface{} {
		return map[string]interface{}{"id": id, "ip": ip, "type": typ, "server": server}
	}
	cases := map[string]struct {
		nodes       []client.Object
		fips        []map[string]interface{}
		wantAssigns map[string]int
		wantLabels  map[string]string // node name -> label value
	}{
		"holder not ready fails over": {
			nodes:       []client.Object{node("a", 1, false, "1.1.1.1"), node("b", 2, true, "")},
			fips:        []map[string]interface{}{fip(10, "1.1.1.1", "ipv4", 1)},
			wantAssigns: map[string]int{"10": 2},
			wantLabels:  map[string]string{"a": "", "b": "1.1.1.1"},
		},
		"cordoned holder loses the IP": {
			nodes:       []client.Object{cordoned(node("a", 1, true, "1.1.1.1")), node("b", 2, true, "")},
			fips:        []map[string]interface{}{fip(10, "1.1.1.1", "ipv4", 1)},
			wantAssigns: map[string]int{"10": 2},
			wantLabels:  map[string]string{"a": "", "b": "1.1.1.1"},
		},
		"healthy holder is left alone": {
			nodes:       []client.Object{node("a", 1, true, "1.1.1.1"), node("b", 2, true, "")},
			fips:        []map[string]interface{}{fip(10, "1.1.1.1", "ipv4", 1)},
			wantAssigns: map[string]int{},
			wantLabels:  map[string]string{"a": "1.1.1.1", "b": ""},
		},
		"every page is read, each IP gets its own node, IPv6 is skipped": {
			nodes: []client.Object{node("a", 1, true, ""), node("b", 2, true, "")},
			fips: []map[string]interface{}{
				fip(10, "1.1.1.1", "ipv4", nil), fip(11, "2a01:4f8::/64", "ipv6", nil), fip(12, "2.2.2.2", "ipv4", nil),
			},
			wantAssigns: map[string]int{"10": 1, "12": 2},
			wantLabels:  map[string]string{"a": "1.1.1.1", "b": "2.2.2.2"},
		},
		"server outside the cluster keeps the IP": {
			nodes:       []client.Object{node("a", 1, true, "")},
			fips:        []map[string]interface{}{fip(10, "1.1.1.1", "ipv4", 99)},
			wantAssigns: map[string]int{},
			wantLabels:  map[string]string{"a": ""},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			api := &fakeHCloud{fips: c.fips, assigns: map[string]int{}}
			srv := httptest.NewServer(api)
			defer srv.Close()
			r := &Reconciler{
				Client:   fake.NewClientBuilder().WithObjects(c.nodes...).Build(),
				HCloud:   hcloud.NewClient(hcloud.WithEndpoint(srv.URL), hcloud.WithToken("x"), hcloud.WithPollInterval(time.Millisecond)),
				limit:    flowcontrol.NewFakeAlwaysRateLimiter(),
				recorder: record.NewFakeRecorder(10),
			}
			r.FloatingIP.Label = label
			if err := r.reconcileFloatingIPs(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(api.assigns, c.wantAssigns) {
				t.Errorf("assignments: got %v, want %v", api.assigns, c.wantAssigns)
			}
			for nodeName, want := range c.wantLabels {
				var n corev1.Node
				if err := r.Get(context.Background(), client.ObjectKey{Name: nodeName}, &n); err != nil {
					t.Fatal(err)
				}
				if got := n.Labels[label]; got != want {
					t.Errorf("node %s label: got %q, want %q", nodeName, got, want)
				}
			}
		})
	}
}
