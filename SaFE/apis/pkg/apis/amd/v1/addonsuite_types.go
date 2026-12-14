/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	AddonSuiteKind = "AddonSuite"

	// DefaultDataplaneNamespace is where a suite installs its services unless spec.namespace says otherwise.
	DefaultDataplaneNamespace = "primus-safe-dataplane"
	// DefaultSuiteMaxParallelServices is how many services of one layer are installed at once on a cluster.
	DefaultSuiteMaxParallelServices = 3

	// AddonSuiteConditionReady is true when every selected cluster is Ready.
	AddonSuiteConditionReady = "Ready"
)

// +kubebuilder:validation:Enum=pods;crds;workloads
type SuiteWaitTarget string

const (
	// SuiteWaitPods waits until every Pod the release manifest defines itself is ready. The Pods of a workload are
	// covered by SuiteWaitWorkloads.
	SuiteWaitPods SuiteWaitTarget = "pods"
	// SuiteWaitCRDs waits until every CRD of the release manifest is established.
	SuiteWaitCRDs SuiteWaitTarget = "crds"
	// SuiteWaitWorkloads waits until every Deployment, StatefulSet, DaemonSet, ReplicaSet and ReplicationController of
	// the release manifest is ready and every Job has succeeded, as helm's --wait judges them.
	SuiteWaitWorkloads SuiteWaitTarget = "workloads"
)

// +kubebuilder:validation:Enum=install;upgrade
type SuiteJobTrigger string

const (
	SuiteJobOnInstall SuiteJobTrigger = "install"
	SuiteJobOnUpgrade SuiteJobTrigger = "upgrade"
)

type SuiteClusterPhase string

const (
	SuiteClusterPending      SuiteClusterPhase = "Pending"
	SuiteClusterInstalling   SuiteClusterPhase = "Installing"
	SuiteClusterReady        SuiteClusterPhase = "Ready"
	SuiteClusterUpgrading    SuiteClusterPhase = "Upgrading"
	SuiteClusterUninstalling SuiteClusterPhase = "Uninstalling"
	// SuiteClusterDegraded means every service was installed once, but at least one is no longer healthy.
	SuiteClusterDegraded SuiteClusterPhase = "Degraded"
	// SuiteClusterFailed means a service failed: helm reports its release as failed, or it was not ready within its
	// timeout. The services that depend on it are not installed.
	SuiteClusterFailed SuiteClusterPhase = "Failed"
)

type SuiteServicePhase string

const (
	SuiteServicePending SuiteServicePhase = "Pending"
	// SuiteServiceBlocked means a service it depends on is not ready yet, or has failed.
	SuiteServiceBlocked      SuiteServicePhase = "Blocked"
	SuiteServiceInstalling   SuiteServicePhase = "Installing"
	SuiteServiceReady        SuiteServicePhase = "Ready"
	SuiteServiceFailed       SuiteServicePhase = "Failed"
	SuiteServiceDisabled     SuiteServicePhase = "Disabled"
	SuiteServiceUninstalling SuiteServicePhase = "Uninstalling"
)

// SuiteServiceReason says why a service failed.
// +kubebuilder:validation:Enum=NameConflict;ReleaseConflict;HelmFailed;Timeout;InvalidValues;NamespaceMoved
type SuiteServiceReason string

const (
	// SuiteServiceNameConflict: an Addon that does not belong to the suite has the name the suite generates.
	SuiteServiceNameConflict SuiteServiceReason = "NameConflict"
	// SuiteServiceReleaseConflict: another Addon drives the helm release of the service on the cluster.
	SuiteServiceReleaseConflict SuiteServiceReason = "ReleaseConflict"
	// SuiteServiceHelmFailed: helm failed to install or upgrade the release; the Addon controller retries it.
	SuiteServiceHelmFailed SuiteServiceReason = "HelmFailed"
	// SuiteServiceTimeout: the service was not ready within its wait timeout. Only this failure is retried by
	// AddonSuiteRetryAnnotation; the others clear once their cause is gone.
	SuiteServiceTimeout SuiteServiceReason = "Timeout"
	// SuiteServiceInvalidValues: the service's values do not render.
	SuiteServiceInvalidValues SuiteServiceReason = "InvalidValues"
	// SuiteServiceNamespaceMoved: the service's Addon on the cluster runs its release in another namespace than the
	// suite now names, as when a service is removed and added back in another namespace before its Addon is gone.
	SuiteServiceNamespaceMoved SuiteServiceReason = "NamespaceMoved"
)

// +kubebuilder:rbac:groups=amd.com,resources=addonsuites,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=amd.com,resources=addonsuites/status,verbs=get;update;patch
// +kubebuilder:webhook:path=/validate-amd-primus-safe-v1-addonsuite,mutating=false,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=addonsuites,verbs=create;update,versions=v1,name=vaddonsuite.kb.io,admissionReviewVersions={v1,v1beta1}

// AddonSuite installs and upgrades a set of data-plane services on a set of clusters.
// For each service it generates one AddonTemplate (<suite>-<service>.<version>), and on each selected cluster one
// Addon (<cluster>.<suite>.<service>), in the order given by the services' dependsOn. Installing a single release is
// still done by the Addon controller. The suite name is a label value on everything it generates, so it is a DNS
// label of at most 63 characters, without dots.
//
// The generated objects carry the labels primus-safe.addon.suite and primus-safe.addon.service and change only
// through the suite: the webhook refuses edits to them by anyone but the suite controller, and refuses default
// AddonTemplates and Addons that take a name the suite generates. Uninstalling a service keeps its persistent
// volumes unless the annotation primus-safe.addon.suite.purge-data names it.
//
// A service whose release already exists on a cluster, driven by no other Addon, is taken over as it is: helm refuses
// to install the name again, the Addon records the deployed release, and helm runs only once the service's chart
// version or values change. That upgrade replaces the release's values with the suite's, so a suite taking over a
// release carries the values the release was deployed with. Only a release helm reports deployed is taken over: one
// that is pending or failed leaves the service failed, and is neither upgraded nor uninstalled by it. A deployed
// release of another chart or chart version than the service's is upgraded to the service's at once. To hand a release
// over from another Addon: annotate that Addon with primus-safe.addon.keep-release=true, which lets the suite be
// written while the Addon still exists; write the suite, whose service waits with ReleaseConflict; then delete the
// Addon, which leaves the release installed. The annotation cannot be removed while a suite waits for the release,
// and an Addon deleted with it while nobody takes the release over uninstalls it as usual. A default AddonTemplate
// does not create its Addon on a release that an Addon drives or a suite selecting the cluster installs.
//
// Trust boundary: charts, values and job images, commands and args are free text rendered as templates, and all of
// them run on every selected data-plane cluster with the permissions the charts and jobs ask for. Whoever can create
// or update an AddonSuite can therefore run any image with any command there, so only platform administrators may
// write AddonSuites.
//
// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Paused",type=boolean,JSONPath=`.spec.paused`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the suite name must be a DNS label of at most 63 characters, since it is a label value on the objects the suite generates"
type AddonSuite struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AddonSuiteSpec   `json:"spec"`
	Status AddonSuiteStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

type AddonSuiteList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AddonSuite `json:"items"`
}

// +kubebuilder:validation:XValidation:rule="self.services.all(s, !has(s.dependsOn) || s.dependsOn.all(d, d != s.name && self.services.exists(o, o.name == d)))",message="dependsOn must name other services of the suite"
// +kubebuilder:validation:XValidation:rule="self.services.all(s, !has(s.dependsOn) || s.dependsOn.all(d, self.services.all(o, o.name != d || !has(o.enabled) || o.enabled)))",message="a service must not depend on a disabled service"
// +kubebuilder:validation:XValidation:rule="!has(self.clusterOverrides) || self.clusterOverrides.all(c, !has(c.services) || c.services.all(o, self.services.exists(s, s.name == o.name)))",message="clusterOverrides must name services of the suite"
// +kubebuilder:validation:XValidation:rule="!has(self.clusterOverrides) || !has(self.clusters.names) || self.clusterOverrides.all(c, c.cluster in self.clusters.names)",message="clusterOverrides must name selected clusters"
// +kubebuilder:validation:XValidation:rule="!has(self.rollout) || !has(self.rollout.order) || !has(self.clusters.names) || self.rollout.order.all(c, c in self.clusters.names)",message="rollout.order must name selected clusters"
type AddonSuiteSpec struct {
	// Clusters selects the clusters the suite is installed on.
	Clusters SuiteClusterSelector `json:"clusters"`
	// Namespace the services are installed into on every selected cluster. Defaults to primus-safe-dataplane.
	// It cannot be changed afterwards: the installed releases would stay in the old namespace while everything
	// else moved to the new one. To move a suite, uninstall it and install it again.
	// +optional
	// +kubebuilder:default=primus-safe-dataplane
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="namespace is immutable: the releases of a suite stay in the namespace they were installed in"
	Namespace string `json:"namespace,omitempty"`
	// Params are default parameters shared by all clusters, referenced in values as {{ .params.<name> }}.
	// +optional
	Params map[string]string `json:"params,omitempty"`
	// Services of the suite. The install order follows dependsOn only. References in dependsOn and
	// clusterOverrides are checked here; dependency cycles are rejected by the webhook.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=50
	Services []SuiteService `json:"services"`
	// ClusterOverrides change parameters and services for one cluster. When clusters are chosen by a label
	// selector, the webhook warns about overrides for clusters the selector does not match.
	// +optional
	// +listType=map
	// +listMapKey=cluster
	// +kubebuilder:validation:MaxItems=100
	ClusterOverrides []SuiteClusterOverride `json:"clusterOverrides,omitempty"`
	// Rollout controls the order of clusters on upgrade and the parallelism inside a cluster.
	// +optional
	Rollout *SuiteRollout `json:"rollout,omitempty"`
	// Paused stops reconciling; nothing is installed, upgraded or uninstalled while it is true.
	// +optional
	Paused bool `json:"paused,omitempty"`
}

// SuiteClusterSelector selects clusters either by name or by Cluster labels, not both.
// +kubebuilder:validation:XValidation:rule="has(self.names) != has(self.selector)",message="set exactly one of names and selector"
type SuiteClusterSelector struct {
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=200
	// +kubebuilder:validation:items:MaxLength=63
	Names []string `json:"names,omitempty"`
	// +optional
	Selector *metav1.LabelSelector `json:"selector,omitempty"`
}

type SuiteService struct {
	// Name of the service, unique in the suite. It names the generated AddonTemplate and Addons and is their
	// helm release name, so the 40-character limit keeps releases within helm's 53. The release is
	// <namespace>/<service> on each cluster and belongs to one Addon: the webhook refuses a suite whose release on
	// a selected cluster is another suite's or another Addon's, and the controller does not install a release that
	// another Addon drives, such as on a cluster a selector matches later.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=40
	Name string `json:"name"`
	// Namespace of this service's release, in place of spec.namespace. It lets one suite take over releases that
	// already live in namespaces of their own. Like spec.namespace, it cannot be changed afterwards: the webhook
	// refuses an update that moves an existing service to another namespace.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace,omitempty"`
	// Chart of the service. Changing the version upgrades the service.
	Chart SuiteChart `json:"chart"`
	// Values is the default helm values, a Go template over .params and the cluster.
	// +optional
	Values string `json:"values,omitempty"`
	// DependsOn lists the services that must be ready before this one is installed.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=50
	// +kubebuilder:validation:items:MaxLength=40
	DependsOn []string `json:"dependsOn,omitempty"`
	// Wait lists what must be ready after the release is deployed before the service counts as ready.
	// +optional
	Wait *SuiteWait `json:"wait,omitempty"`
	// Jobs run on the data-plane cluster, such as database migrations or CRD updates.
	// A service is not ready until its jobs for the current install or upgrade have succeeded.
	// +optional
	// +listType=map
	// +listMapKey=name
	Jobs []SuiteJob `json:"jobs,omitempty"`
	// Checks are read-only checks done before installing.
	// +optional
	Checks *SuiteChecks `json:"checks,omitempty"`
	// Enabled defaults to true. A disabled service is not installed and must not be depended on.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
}

type SuiteChart struct {
	// URL of the chart, e.g. oci://registry/primussafe/victoriametrics.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	URL string `json:"url"`
	// Version of the chart. It is part of the generated AddonTemplate name, so it is limited to lowercase letters,
	// digits, '-' and '.'; versions with a build suffix (+...) or uppercase letters are not accepted. A version
	// stands for one chart: the webhook refuses a new url under a version the suite already generated a template
	// for, since nothing would make helm run again.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Version string `json:"version"`
	// +optional
	PlainHTTP bool `json:"plainHttp,omitempty"`
}

type SuiteWait struct {
	// Timeout for the whole wait. A service that is not ready by then counts as failed.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
	// +optional
	// +listType=set
	For []SuiteWaitTarget `json:"for,omitempty"`
}

type SuiteJob struct {
	// Name of the job. Job names on the data plane are built from it and the service name, so it is kept short.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=40
	Name string `json:"name"`
	// Image of the job, a Go template like values. Image, command and args are not restricted: see the trust
	// boundary on AddonSuite.
	Image string `json:"image"`
	// +optional
	Command []string `json:"command,omitempty"`
	// +optional
	Args []string `json:"args,omitempty"`
	// RunOn says on which events the job runs. Jobs must be safe to run more than once.
	// +kubebuilder:validation:MinItems=1
	// +listType=set
	RunOn []SuiteJobTrigger `json:"runOn"`
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
}

type SuiteChecks struct {
	// StorageClass that must exist on the cluster.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	StorageClass string `json:"storageClass,omitempty"`
	// Secrets that must exist in the suite namespace.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=50
	// +kubebuilder:validation:items:MaxLength=253
	Secrets []string `json:"secrets,omitempty"`
	// NodeLabels that at least one node must carry, as key or key=value.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=50
	// +kubebuilder:validation:items:MaxLength=381
	NodeLabels []string `json:"nodeLabels,omitempty"`
}

type SuiteClusterOverride struct {
	// +kubebuilder:validation:MaxLength=63
	Cluster string `json:"cluster"`
	// Params for this cluster, merged over spec.params.
	// +optional
	Params map[string]string `json:"params,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=50
	Services []SuiteServiceOverride `json:"services,omitempty"`
}

type SuiteServiceOverride struct {
	// +kubebuilder:validation:MaxLength=40
	Name string `json:"name"`
	// Values merged over the service's values on this cluster.
	// +optional
	Values string `json:"values,omitempty"`
	// Enabled turns the service off, or on, for this cluster only.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
}

type SuiteRollout struct {
	// Order of clusters on upgrade; clusters not listed follow by name. Clusters are upgraded one at a time,
	// and the rollout stops at the first cluster that fails. The order matters, so the list is atomic.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=200
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.all(c, self.exists_one(o, o == c))",message="a cluster appears more than once in rollout.order"
	Order []string `json:"order,omitempty"`
	// MaxParallelServices is how many services of one layer are installed at once on a cluster. Defaults to 3.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=20
	MaxParallelServices int32 `json:"maxParallelServices,omitempty"`
}

type AddonSuiteStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Templates generated for the services.
	// +optional
	// +listType=map
	// +listMapKey=service
	Templates []SuiteTemplateStatus `json:"templates,omitempty"`
	// Clusters holds the progress on each selected cluster. The controller resumes from here after a restart.
	// +optional
	// +listType=map
	// +listMapKey=name
	Clusters []SuiteClusterStatus `json:"clusters,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

type SuiteTemplateStatus struct {
	Service       string `json:"service"`
	AddonTemplate string `json:"addonTemplate"`
	Version       string `json:"version"`
}

type SuiteClusterStatus struct {
	Name  string            `json:"name"`
	Phase SuiteClusterPhase `json:"phase"`
	// Message names the service that blocks the cluster, and why.
	// +optional
	Message string `json:"message,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=name
	Services []SuiteServiceStatus `json:"services,omitempty"`
}

type SuiteServiceStatus struct {
	Name  string            `json:"name"`
	Phase SuiteServicePhase `json:"phase"`
	// Addon generated for the service on this cluster.
	// +optional
	Addon string `json:"addon,omitempty"`
	// Version of the chart helm deployed on this cluster, from the AddonTemplate the Addon was last deployed from;
	// empty before the first deployment. During an upgrade it is the previous version until helm deploys the new
	// one; the target is the service's chart.version.
	// +optional
	Version string `json:"version,omitempty"`
	// Healthy is taken from the Addon's Healthy condition; nil until the Addon reports it.
	// +optional
	Healthy *bool `json:"healthy,omitempty"`
	// Reason says why the service failed; set only while the phase is Failed.
	// +optional
	Reason SuiteServiceReason `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// StartedAt is when the current install, upgrade or wait began.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
}

// SuiteAddonTemplateName is the name of the AddonTemplate a suite generates for a service.
func SuiteAddonTemplateName(suite, service, version string) string {
	return suite + "-" + service + "." + version
}

// SuiteAddonName is the name of the Addon a suite generates for a service on a cluster: <cluster>.<suite>.<service>.
// Suite and service names are DNS labels without dots, so the name is unique per cluster, suite and service even
// when cluster, suite or service names contain dashes, and it never takes the <cluster>-<component> name of a
// default Addon.
func SuiteAddonName(cluster, suite, service string) string {
	return cluster + "." + suite + "." + service
}

// IsEnabled reports whether the service is enabled, which is the default.
func (s *SuiteService) IsEnabled() bool {
	return s.Enabled == nil || *s.Enabled
}

func init() {
	SchemeBuilder.Register(&AddonSuite{}, &AddonSuiteList{})
}
