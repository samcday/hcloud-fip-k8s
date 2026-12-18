package v1alpha1

import (
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	cfg "sigs.k8s.io/controller-runtime/pkg/config/v1alpha1"
)

// +kubebuilder:object:root=true

// Config is the configuration for hcloud-fip-k8s
type Config struct {
	metav1.TypeMeta                        `json:",inline"`
	cfg.ControllerManagerConfigurationSpec `json:",inline"`

	HCloud     HCloud     `json:"hcloud,omitempty"`
	FloatingIP FloatingIP `json:"floatingIP,omitempty"`
}

type HCloud struct {
	// Token is a token for the Hetzner Cloud API, HCLOUD_TOKEN overrides this, if set
	Token    string `json:"token,omitempty""`
	Endpoint string `json:"endpoint,omitempty"`
	// PollInterval is the interval in milliseconds to poll the hcloud API for action progress
	// see https://pkg.go.dev/github.com/hetznercloud/hcloud-go/hcloud?#WithPollInterval
	PollInterval       int64  `json:"pollInterval,omitempty"`
	ApplicationName    string `json:"applicationName,omitempty"`
	ApplicationVersion string `json:"applicationVersion,omitempty"`
}

type FloatingIP struct {
	Selector        string                `json:"selector,omitempty"`
	Label           string                `json:"label,omitempty"`
	NodeSelector    *metav1.LabelSelector `json:"nodeSelector,omitempty"`
	JobNamespace    string                `json:"jobNamespace,omitempty"`
	SetupAnnotation string                `json:"setupAnnotation,omitempty"`
	SetupJob        batchv1.JobSpec       `json:"setupJob,omitempty"`
	TeardownJob     batchv1.JobSpec       `json:"teardownJob,omitempty"`
	// Interval is the interval in seconds to poll the hcloud API for floating IP changes. Defaults to 15.
	Interval int `json:"interval,omitempty"`
}

func init() {
	SchemeBuilder.Register(&Config{})
}
