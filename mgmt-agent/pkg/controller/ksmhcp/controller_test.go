// Copyright 2025 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package ksmhcp

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/yaml"

	"github.com/Azure/ARO-Tools/testutil"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hcplisters "github.com/openshift/hypershift/client/listers/hypershift/v1beta1"
)

// wantConditionMetrics spells out the IngressController condition metrics and
// the condition each one exports, independently of the implementation, so that
// the tests catch an unintended change to ingressControllerConditionMetrics.
var wantConditionMetrics = []struct {
	name      string
	condition string
}{
	{name: "ingresscontroller_available", condition: "Available"},
	{name: "ingresscontroller_load_balancer_ready", condition: "LoadBalancerReady"},
	{name: "ingresscontroller_dns_ready", condition: "DNSReady"},
	{name: "ingresscontroller_deployment_available", condition: "DeploymentAvailable"},
}

func wantConditionMetricNames() []string {
	names := make([]string, 0, len(wantConditionMetrics))
	for _, m := range wantConditionMetrics {
		names = append(names, m.name)
	}
	return names
}

// otherMetricNames are series the identity relabelings must not touch: the
// other allowlisted KSM metrics, synthetic scrape series, and near misses of
// the condition metric names.
var otherMetricNames = []string{
	"kube_node_status_condition",
	"kube_node_info",
	"ingresscontroller_info",
	"kube_node_spec_unschedulable",
	"up",
	"scrape_samples_scraped",
	"ingresscontroller_available_total",
	"xingresscontroller_available",
	"ingresscontroller_dns",
	"ingresscontroller_load_balancer_ready_info",
}

var testOwnerRef = metav1.OwnerReference{
	APIVersion: "hypershift.openshift.io/v1beta1",
	Kind:       "HostedControlPlane",
	Name:       "test-hcp",
	UID:        "uid-123",
}

var testIdentity = clusterIdentity{
	clusterID:  "6f1c2b3a-4d5e-4f60-8a7b-9c0d1e2f3a4b",
	resourceID: "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/test-rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/test-cluster",
}

func TestIsKubeAPIServerAvailable(t *testing.T) {
	tests := []struct {
		name       string
		conditions []metav1.Condition
		want       bool
	}{
		{
			name: "HCP ready with KubeAPIServer available",
			conditions: []metav1.Condition{
				{Type: "EtcdAvailable", Status: metav1.ConditionTrue},
				{Type: "KubeAPIServerAvailable", Status: metav1.ConditionTrue},
				{Type: "Available", Status: metav1.ConditionTrue},
			},
			want: true,
		},
		{
			name: "HCP provisioning, KubeAPIServer not yet available",
			conditions: []metav1.Condition{
				{Type: "EtcdAvailable", Status: metav1.ConditionTrue},
				{Type: "KubeAPIServerAvailable", Status: metav1.ConditionFalse},
			},
			want: false,
		},
		{
			name: "HCP early provisioning, no KubeAPIServer condition yet",
			conditions: []metav1.Condition{
				{Type: "InfrastructureReady", Status: metav1.ConditionTrue},
			},
			want: false,
		},
		{
			name: "empty status, freshly created HCP",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hcp := &hypershiftv1beta1.HostedControlPlane{
				Status: hypershiftv1beta1.HostedControlPlaneStatus{
					Conditions: tt.conditions,
				},
			}
			if got := isKubeAPIServerAvailable(hcp); got != tt.want {
				t.Errorf("isKubeAPIServerAvailable() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildConfigMap(t *testing.T) {
	cm := buildConfigMap("ocm-arohcppers-abc123-xyz", metav1.OwnerReference{
		APIVersion: "hypershift.openshift.io/v1beta1",
		Kind:       "HostedControlPlane",
		Name:       "test-hcp",
		UID:        "uid-123",
	})

	testutil.CompareWithFixture(t, cm)
}

func TestBuildDeployment(t *testing.T) {
	dep := buildDeployment(
		"ocm-arohcppers-abc123-xyz",
		"mcr.microsoft.com/oss/v2/kubernetes/kube-state-metrics@sha256:abc",
		serviceNetworkKubeconfigSecret,
		serviceNetworkKubeconfigKey,
		metav1.OwnerReference{
			APIVersion: "hypershift.openshift.io/v1beta1",
			Kind:       "HostedControlPlane",
			Name:       "test-hcp",
			UID:        "uid-123",
		},
	)

	testutil.CompareWithFixture(t, dep)
}

func TestBuildService(t *testing.T) {
	svc := buildService("ocm-arohcppers-abc123-xyz", metav1.OwnerReference{
		APIVersion: "hypershift.openshift.io/v1beta1",
		Kind:       "HostedControlPlane",
		Name:       "test-hcp",
		UID:        "uid-123",
	})

	testutil.CompareWithFixture(t, svc)
}

func TestBuildServiceMonitor(t *testing.T) {
	sm, err := buildServiceMonitor("ocm-arohcppers-abc123-xyz", DefaultMonitoringAPIGroup, clusterIdentity{}, metav1.OwnerReference{
		APIVersion: "hypershift.openshift.io/v1beta1",
		Kind:       "HostedControlPlane",
		Name:       "test-hcp",
		UID:        "uid-123",
	})
	if err != nil {
		t.Fatalf("buildServiceMonitor() error: %v", err)
	}

	testutil.CompareWithFixture(t, sm)
}

// TestBuildServiceMonitorAMAGroup verifies that in AMA mode the KSM monitor is
// emitted directly as the azmonitoring.coreos.com type AMA discovers, so it does
// not have to be created as monitoring.coreos.com and translated (which would
// duplicate the microsoft_metrics_include_label relabel rule).
func TestBuildServiceMonitorAMAGroup(t *testing.T) {
	const amaGroup = "azmonitoring.coreos.com"
	sm, err := buildServiceMonitor("ocm-arohcppers-abc123-xyz", amaGroup, clusterIdentity{}, metav1.OwnerReference{
		APIVersion: "hypershift.openshift.io/v1beta1",
		Kind:       "HostedControlPlane",
		Name:       "test-hcp",
		UID:        "uid-123",
	})
	if err != nil {
		t.Fatalf("buildServiceMonitor() error: %v", err)
	}

	if got, want := sm.GetAPIVersion(), amaGroup+"/v1"; got != want {
		t.Errorf("apiVersion = %q, want %q", got, want)
	}
	if got, want := ServiceMonitorGVRForGroup(amaGroup).Group, amaGroup; got != want {
		t.Errorf("ServiceMonitorGVRForGroup group = %q, want %q", got, want)
	}
}

// TestBuildServiceMonitorWithIdentity verifies the identity relabelings of the
// OSS monitoring.coreos.com monitor.
func TestBuildServiceMonitorWithIdentity(t *testing.T) {
	sm, err := buildServiceMonitor("ocm-arohcppers-abc123-xyz", DefaultMonitoringAPIGroup, testIdentity, testOwnerRef)
	if err != nil {
		t.Fatalf("buildServiceMonitor() error: %v", err)
	}

	if got, want := sm.GetAPIVersion(), DefaultMonitoringAPIGroup+"/v1"; got != want {
		t.Errorf("apiVersion = %q, want %q", got, want)
	}
	checkIdentityRelabelings(t, sm, testIdentity)
	testutil.CompareWithFixture(t, sm)
}

// TestBuildServiceMonitorWithIdentityAMAGroup verifies that the AMA
// azmonitoring.coreos.com monitor carries the same identity relabelings.
func TestBuildServiceMonitorWithIdentityAMAGroup(t *testing.T) {
	sm, err := buildServiceMonitor("ocm-arohcppers-abc123-xyz", AMAMonitoringAPIGroup, testIdentity, testOwnerRef)
	if err != nil {
		t.Fatalf("buildServiceMonitor() error: %v", err)
	}

	if got, want := sm.GetAPIVersion(), AMAMonitoringAPIGroup+"/v1"; got != want {
		t.Errorf("apiVersion = %q, want %q", got, want)
	}
	checkIdentityRelabelings(t, sm, testIdentity)
	testutil.CompareWithFixture(t, sm)
}

// checkIdentityRelabelings verifies that the identity reaches the monitor only
// as metric relabelings appended after the unchanged existing rules, and that
// those relabelings label the IngressController condition metrics and nothing else.
func checkIdentityRelabelings(t *testing.T, sm *unstructured.Unstructured, identity clusterIdentity) {
	t.Helper()

	var monitor monitoringv1.ServiceMonitor
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(sm.Object, &monitor); err != nil {
		t.Fatalf("failed to convert the ServiceMonitor: %v", err)
	}
	if len(monitor.Spec.TargetLabels) != 0 {
		t.Errorf("targetLabels = %v, want none: identity must not be attached to every series of the target", monitor.Spec.TargetLabels)
	}
	if len(monitor.Spec.Endpoints) != 1 {
		t.Fatalf("got %d endpoints, want 1", len(monitor.Spec.Endpoints))
	}
	endpoint := monitor.Spec.Endpoints[0]

	wantRelabelings := []monitoringv1.RelabelConfig{
		{TargetLabel: "microsoft_metrics_include_label", Replacement: ptr.To("hcp"), Action: "replace"},
	}
	if diff := cmp.Diff(wantRelabelings, endpoint.RelabelConfigs); diff != "" {
		t.Errorf("target relabelings changed (-want +got):\n%s", diff)
	}

	wantExistingMetricRelabelings := []monitoringv1.RelabelConfig{
		{TargetLabel: "hostedcontrolplane", Replacement: ptr.To(monitor.Namespace), Action: "replace"},
		{SourceLabels: []monitoringv1.LabelName{"exported_namespace"}, TargetLabel: "namespace", Regex: "(.+)", Action: "replace"},
	}
	if len(endpoint.MetricRelabelConfigs) < len(wantExistingMetricRelabelings) {
		t.Fatalf("got %d metric relabelings, want at least %d", len(endpoint.MetricRelabelConfigs), len(wantExistingMetricRelabelings))
	}
	if diff := cmp.Diff(wantExistingMetricRelabelings, endpoint.MetricRelabelConfigs[:len(wantExistingMetricRelabelings)]); diff != "" {
		t.Errorf("existing metric relabelings changed (-want +got):\n%s", diff)
	}

	identityRules := endpoint.MetricRelabelConfigs[len(wantExistingMetricRelabelings):]
	wantLabels := map[string]string{}
	if identity.clusterID != "" {
		wantLabels[clusterIDLabel] = identity.clusterID
	}
	if identity.resourceID != "" {
		wantLabels[resourceIDLabel] = identity.resourceID
	}
	for _, name := range wantConditionMetricNames() {
		if diff := cmp.Diff(wantLabels, labelsSetByRules(t, identityRules, name)); diff != "" {
			t.Errorf("identity labels on %s (-want +got):\n%s", name, diff)
		}
	}
	for _, name := range otherMetricNames {
		if got := labelsSetByRules(t, identityRules, name); len(got) != 0 {
			t.Errorf("identity relabelings set %v on %s, want no labels", got, name)
		}
	}
}

// labelsSetByRules returns the labels that the identity metric relabelings set
// on a series named metricName, following the Prometheus replace action.
func labelsSetByRules(t *testing.T, rules []monitoringv1.RelabelConfig, metricName string) map[string]string {
	t.Helper()

	set := map[string]string{}
	for _, rule := range rules {
		if rule.Action != "replace" || !slices.Equal(rule.SourceLabels, []monitoringv1.LabelName{"__name__"}) || rule.Replacement == nil {
			t.Fatalf("unexpected identity relabeling %+v: want action replace on sourceLabels [__name__] with a replacement", rule)
		}
		// Prometheus anchors relabel regexes at both ends.
		re, err := regexp.Compile("^(?s:" + rule.Regex + ")$")
		if err != nil {
			t.Fatalf("invalid relabel regex %q: %v", rule.Regex, err)
		}
		match := re.FindStringSubmatchIndex(metricName)
		if match == nil {
			continue
		}
		set[rule.TargetLabel] = string(re.ExpandString(nil, *rule.Replacement, metricName, match))
	}
	return set
}

func TestIdentityMetricRelabelConfigs(t *testing.T) {
	tests := []struct {
		name     string
		identity clusterIdentity
		want     map[string]string
	}{
		{
			name:     "empty identity adds no relabelings",
			identity: clusterIdentity{},
			want:     map[string]string{},
		},
		{
			name:     "cluster ID only",
			identity: clusterIdentity{clusterID: testIdentity.clusterID},
			want:     map[string]string{clusterIDLabel: testIdentity.clusterID},
		},
		{
			name:     "resource ID only",
			identity: clusterIdentity{resourceID: testIdentity.resourceID},
			want:     map[string]string{resourceIDLabel: testIdentity.resourceID},
		},
		{
			name:     "full identity",
			identity: testIdentity,
			want:     map[string]string{clusterIDLabel: testIdentity.clusterID, resourceIDLabel: testIdentity.resourceID},
		},
		{
			name:     "dollar signs are kept literally",
			identity: clusterIdentity{clusterID: "id-$1-${x}-$$", resourceID: "/resourceGroups/$name"},
			want:     map[string]string{clusterIDLabel: "id-$1-${x}-$$", resourceIDLabel: "/resourceGroups/$name"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rules := identityMetricRelabelConfigs(tt.identity)
			if len(rules) != len(tt.want) {
				t.Fatalf("got %d relabelings, want %d: %+v", len(rules), len(tt.want), rules)
			}
			for _, name := range wantConditionMetricNames() {
				if diff := cmp.Diff(tt.want, labelsSetByRules(t, rules, name)); diff != "" {
					t.Errorf("labels set on %s (-want +got):\n%s", name, diff)
				}
			}
			for _, name := range otherMetricNames {
				if got := labelsSetByRules(t, rules, name); len(got) != 0 {
					t.Errorf("relabelings set %v on %s, want no labels", got, name)
				}
			}
		})
	}
}

// TestResolveIdentity verifies that each HostedControlPlane gets the identity of
// its own cluster, and that a value that cannot be found is left empty.
func TestResolveIdentity(t *testing.T) {
	const (
		namespaceA                 = "ocm-arohcppers-aaa111-cluster-a"
		namespaceB                 = "ocm-arohcppers-bbb222-cluster-b"
		namespaceWithoutAnnotation = "ocm-arohcppers-ccc333-cluster-c"
		resourceIDA                = "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg-a/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-a"
		resourceIDB                = "/subscriptions/00000000-0000-0000-0000-00000000000b/resourceGroups/rg-b/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/cluster-b"
	)

	namespaces := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, ns := range []*corev1.Namespace{
		{ObjectMeta: metav1.ObjectMeta{Name: namespaceA, Annotations: map[string]string{hypershiftv1beta1.ManagedAzureResourceIDAnnotation: resourceIDA}}},
		{ObjectMeta: metav1.ObjectMeta{Name: namespaceB, Annotations: map[string]string{hypershiftv1beta1.ManagedAzureResourceIDAnnotation: resourceIDB}}},
		{ObjectMeta: metav1.ObjectMeta{Name: namespaceWithoutAnnotation, Annotations: map[string]string{"unrelated": "value"}}},
	} {
		if err := namespaces.Add(ns); err != nil {
			t.Fatalf("failed to add namespace %q to the lister: %v", ns.Name, err)
		}
	}
	c := &KSMHCPController{namespaceLister: corelisters.NewNamespaceLister(namespaces)}

	hcp := func(namespace, clusterID string) *hypershiftv1beta1.HostedControlPlane {
		return &hypershiftv1beta1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "test-hcp"},
			Spec:       hypershiftv1beta1.HostedControlPlaneSpec{ClusterID: clusterID},
		}
	}

	tests := []struct {
		name string
		hcp  *hypershiftv1beta1.HostedControlPlane
		want clusterIdentity
	}{
		// The first two cases share one lister: each HCP must get only the
		// values of its own namespace and cluster.
		{
			name: "HCP in namespace A gets the identity of cluster A",
			hcp:  hcp(namespaceA, "cluster-a-id"),
			want: clusterIdentity{clusterID: "cluster-a-id", resourceID: resourceIDA},
		},
		{
			name: "HCP in namespace B gets the identity of cluster B",
			hcp:  hcp(namespaceB, "cluster-b-id"),
			want: clusterIdentity{clusterID: "cluster-b-id", resourceID: resourceIDB},
		},
		{
			name: "missing clusterID leaves the cluster ID empty",
			hcp:  hcp(namespaceA, ""),
			want: clusterIdentity{resourceID: resourceIDA},
		},
		{
			name: "missing annotation leaves the resource ID empty",
			hcp:  hcp(namespaceWithoutAnnotation, "cluster-c-id"),
			want: clusterIdentity{clusterID: "cluster-c-id"},
		},
		{
			name: "missing namespace leaves the resource ID empty",
			hcp:  hcp("ocm-arohcppers-ddd444-cluster-d", "cluster-d-id"),
			want: clusterIdentity{clusterID: "cluster-d-id"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := c.resolveIdentity(tt.hcp); got != tt.want {
				t.Errorf("resolveIdentity() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestHandleNamespaceChange verifies that a change of the resource ID
// annotation enqueues the HostedControlPlanes of that namespace only.
func TestHandleNamespaceChange(t *testing.T) {
	const annotation = hypershiftv1beta1.ManagedAzureResourceIDAnnotation

	hcps := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, hcp := range []*hypershiftv1beta1.HostedControlPlane{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "ocm-a", Name: "hcp-a"}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "ocm-b", Name: "hcp-b"}},
	} {
		if err := hcps.Add(hcp); err != nil {
			t.Fatalf("failed to add HostedControlPlane %q to the lister: %v", hcp.Name, err)
		}
	}

	namespace := func(name string, annotations map[string]string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations}}
	}

	tests := []struct {
		name   string
		oldObj interface{}
		newObj interface{}
		want   []string
	}{
		{
			name:   "annotation added",
			oldObj: namespace("ocm-a", nil),
			newObj: namespace("ocm-a", map[string]string{annotation: "/id/a"}),
			want:   []string{"ocm-a/hcp-a"},
		},
		{
			name:   "annotation changed",
			oldObj: namespace("ocm-a", map[string]string{annotation: "/id/a"}),
			newObj: namespace("ocm-a", map[string]string{annotation: "/id/a2"}),
			want:   []string{"ocm-a/hcp-a"},
		},
		{
			name:   "annotation removed",
			oldObj: namespace("ocm-a", map[string]string{annotation: "/id/a"}),
			newObj: namespace("ocm-a", nil),
			want:   []string{"ocm-a/hcp-a"},
		},
		{
			name:   "unrelated annotation changed",
			oldObj: namespace("ocm-a", map[string]string{annotation: "/id/a", "unrelated": "1"}),
			newObj: namespace("ocm-a", map[string]string{annotation: "/id/a", "unrelated": "2"}),
		},
		{
			name:   "namespace observed with the annotation",
			newObj: namespace("ocm-b", map[string]string{annotation: "/id/b"}),
			want:   []string{"ocm-b/hcp-b"},
		},
		{
			name:   "namespace observed without the annotation",
			newObj: namespace("ocm-b", nil),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &KSMHCPController{
				hcpLister: hcplisters.NewHostedControlPlaneLister(hcps),
				workqueue: workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
			}
			t.Cleanup(c.workqueue.ShutDown)

			c.handleNamespaceChange(tt.oldObj, tt.newObj)

			var got []string
			for c.workqueue.Len() > 0 {
				key, _ := c.workqueue.Get()
				got = append(got, key)
				c.workqueue.Done(key)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("enqueued keys (-want +got):\n%s", diff)
			}
		})
	}
}

// TestCustomResourceStateConfig parses the KSM custom resource state
// configuration and checks that each IngressController condition metric
// selects its condition by type and is a True/False/Unknown StateSet.
func TestCustomResourceStateConfig(t *testing.T) {
	var config struct {
		Spec struct {
			Resources []struct {
				GroupVersionKind struct {
					Group   string `json:"group"`
					Kind    string `json:"kind"`
					Version string `json:"version"`
				} `json:"groupVersionKind"`
				MetricNamePrefix string `json:"metricNamePrefix"`
				Metrics          []struct {
					Name string `json:"name"`
					Each struct {
						Type     string `json:"type"`
						StateSet *struct {
							Path      []string `json:"path"`
							LabelName string   `json:"labelName"`
							List      []string `json:"list"`
						} `json:"stateSet"`
					} `json:"each"`
				} `json:"metrics"`
			} `json:"resources"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(customResourceStateConfig), &config); err != nil {
		t.Fatalf("failed to parse customResourceStateConfig: %v", err)
	}

	if len(config.Spec.Resources) != 1 {
		t.Fatalf("got %d resources, want 1", len(config.Spec.Resources))
	}
	resource := config.Spec.Resources[0]
	if gvk := resource.GroupVersionKind; gvk.Group != "operator.openshift.io" || gvk.Kind != "IngressController" || gvk.Version != "v1" {
		t.Errorf("groupVersionKind = %+v, want operator.openshift.io/v1 IngressController", gvk)
	}

	conditions := map[string]string{}
	for _, m := range wantConditionMetrics {
		conditions[m.name] = m.condition
	}

	var gotInfo bool
	var gotStateSets []string
	for _, m := range resource.Metrics {
		name := resource.MetricNamePrefix + "_" + m.Name
		switch m.Each.Type {
		case "Info":
			gotInfo = gotInfo || name == "ingresscontroller_info"
			continue
		case "StateSet":
		default:
			t.Errorf("metric %s has unexpected type %q", name, m.Each.Type)
			continue
		}
		gotStateSets = append(gotStateSets, name)

		condition, ok := conditions[name]
		if !ok {
			t.Errorf("unexpected StateSet metric %s", name)
			continue
		}
		if m.Each.StateSet == nil {
			t.Errorf("metric %s has no stateSet", name)
			continue
		}
		wantPath := []string{"status", "conditions", "[type=" + condition + "]", "status"}
		if diff := cmp.Diff(wantPath, m.Each.StateSet.Path); diff != "" {
			t.Errorf("metric %s path (-want +got):\n%s", name, diff)
		}
		if got := m.Each.StateSet.LabelName; got != "status" {
			t.Errorf("metric %s labelName = %q, want %q", name, got, "status")
		}
		if diff := cmp.Diff([]string{"True", "False", "Unknown"}, m.Each.StateSet.List); diff != "" {
			t.Errorf("metric %s list (-want +got):\n%s", name, diff)
		}
	}

	if !gotInfo {
		t.Errorf("ingresscontroller_info metric is missing")
	}
	if diff := cmp.Diff(wantConditionMetricNames(), gotStateSets); diff != "" {
		t.Errorf("StateSet metrics (-want +got):\n%s", diff)
	}
}

// TestMetricAllowlist verifies that the KSM allowlist keeps the original
// entries in their original order and adds exactly the IngressController
// condition metrics.
func TestMetricAllowlist(t *testing.T) {
	dep := buildDeployment("ocm-arohcppers-abc123-xyz", "kube-state-metrics:test", serviceNetworkKubeconfigSecret, serviceNetworkKubeconfigKey, testOwnerRef)

	var allowlists [][]string
	for _, arg := range dep.Spec.Template.Spec.Containers[0].Args {
		if value, ok := strings.CutPrefix(arg, "--metric-allowlist="); ok {
			allowlists = append(allowlists, strings.Split(value, ","))
		}
	}
	if len(allowlists) != 1 {
		t.Fatalf("got %d --metric-allowlist arguments, want 1", len(allowlists))
	}

	want := append([]string{
		"kube_node_status_condition",
		"kube_node_info",
		"ingresscontroller_info",
		"kube_node_spec_unschedulable",
	}, wantConditionMetricNames()...)
	if diff := cmp.Diff(want, allowlists[0]); diff != "" {
		t.Errorf("--metric-allowlist (-want +got):\n%s", diff)
	}
}

// TestDeleteStaleServiceMonitor verifies that when the controller runs in AMA
// mode it removes the leftover monitoring.coreos.com kube-state-metrics monitor
// created before the monitoringApiGroup switch, so only a single active monitor
// remains and the translator does not collide with it.
func TestDeleteStaleServiceMonitor(t *testing.T) {
	ossGVR := ServiceMonitorGVRForGroup(DefaultMonitoringAPIGroup)
	gvrToListKind := map[schema.GroupVersionResource]string{
		ossGVR: "ServiceMonitorList",
		ServiceMonitorGVRForGroup(AMAMonitoringAPIGroup): "ServiceMonitorList",
	}

	stale := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": DefaultMonitoringAPIGroup + "/v1",
		"kind":       "ServiceMonitor",
		"metadata": map[string]any{
			"name":      resourceName,
			"namespace": "ocm-test",
		},
	}}

	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, stale)
	c := &KSMHCPController{dynamicClient: dc, monitoringAPIGroup: AMAMonitoringAPIGroup}

	if err := c.deleteStaleServiceMonitor(context.Background(), "ocm-test"); err != nil {
		t.Fatalf("deleteStaleServiceMonitor() error: %v", err)
	}

	_, err := dc.Resource(ossGVR).Namespace("ocm-test").Get(context.Background(), resourceName, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("expected stale monitor to be deleted, got err %v", err)
	}

	// Idempotent: deleting again when nothing is left is not an error.
	if err := c.deleteStaleServiceMonitor(context.Background(), "ocm-test"); err != nil {
		t.Errorf("deleteStaleServiceMonitor() second call error: %v", err)
	}
}
