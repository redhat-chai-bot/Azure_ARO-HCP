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
	"fmt"
	"regexp"
	"slices"
	"strings"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	appsac "k8s.io/client-go/applyconfigurations/apps/v1"
	coreac "k8s.io/client-go/applyconfigurations/core/v1"
	metaac "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/utils/ptr"
)

const configMapName = resourceName + "-crs-config"

const (
	// clusterIDLabel is the metric label carrying the cluster ID
	// (HostedControlPlane spec.clusterID).
	clusterIDLabel = "_id"
	// resourceIDLabel is the metric label carrying the cluster's Azure resource ID.
	resourceIDLabel = "resource_id"
)

// ingressControllerMetricNamePrefix is the metricNamePrefix of the
// IngressController resource in customResourceStateConfig. KSM exports each
// metric of that resource as <prefix>_<name>.
const ingressControllerMetricNamePrefix = "ingresscontroller"

// ingressControllerConditionMetric ties an IngressController status condition
// to the StateSet metric that exports it.
type ingressControllerConditionMetric struct {
	// conditionType is the status.conditions[].type the metric selects. The
	// condition is looked up by type, never by its position in the list.
	conditionType string
	// metricName is the exported metric name, including the
	// ingressControllerMetricNamePrefix.
	metricName string
}

// ingressControllerConditionMetrics is the single source of the
// IngressController condition metrics. Their customResourceStateConfig entries,
// their --metric-allowlist entries and the regex of the ServiceMonitor identity
// relabelings are all generated from it so they cannot drift apart.
var ingressControllerConditionMetrics = []ingressControllerConditionMetric{
	{conditionType: "Available", metricName: "ingresscontroller_available"},
	{conditionType: "LoadBalancerReady", metricName: "ingresscontroller_load_balancer_ready"},
	{conditionType: "DNSReady", metricName: "ingresscontroller_dns_ready"},
	{conditionType: "DeploymentAvailable", metricName: "ingresscontroller_deployment_available"},
}

// baseMetricAllowlist is the part of the KSM --metric-allowlist that does not
// come from ingressControllerConditionMetrics.
var baseMetricAllowlist = []string{
	"kube_node_status_condition",
	"kube_node_info",
	"ingresscontroller_info",
	"kube_node_spec_unschedulable",
}

// metricAllowlist returns the metrics KSM is allowed to export: the base
// metrics followed by the IngressController condition metrics.
func metricAllowlist() []string {
	allowlist := slices.Clone(baseMetricAllowlist)
	for _, m := range ingressControllerConditionMetrics {
		allowlist = append(allowlist, m.metricName)
	}
	return allowlist
}

// ingressControllerConditionMetricsRegex returns a relabel regex matching the
// names of the IngressController condition metrics. Prometheus anchors relabel
// regexes at both ends, so the alternation only matches these exact names.
func ingressControllerConditionMetricsRegex() string {
	names := make([]string, 0, len(ingressControllerConditionMetrics))
	for _, m := range ingressControllerConditionMetrics {
		names = append(names, regexp.QuoteMeta(m.metricName))
	}
	return strings.Join(names, "|")
}

// Alerts to create based on the ingresscontroller_info metric:
//
//	absent(ingresscontroller_info{name="default"}) for 10m => default ingress missing
//	ingresscontroller_info{name="default",endpoint_publishing_strategy_type!="LoadBalancerService"} for 10m => unexpected endpointPublishingStrategy
//	ingresscontroller_info{name="default",dns_management_policy!="Managed"} for 10m => unexpected dnsManagementPolicy
const ingressControllerResourceConfig = `spec:
  resources:
  - groupVersionKind:
      group: operator.openshift.io
      kind: IngressController
      version: v1
    metricNamePrefix: ` + ingressControllerMetricNamePrefix + `
    labelsFromPath:
      name: [metadata, name]
      namespace: [metadata, namespace]
    metrics:
    - name: "info"
      help: "IngressController configuration"
      each:
        type: Info
        info:
          labelsFromPath:
            default_certificate_name: [spec, defaultCertificate, name]
            endpoint_publishing_strategy_type: [spec, endpointPublishingStrategy, type]
            dns_management_policy: [spec, endpointPublishingStrategy, loadBalancer, dnsManagementPolicy]
            load_balancer_scope: [spec, endpointPublishingStrategy, loadBalancer, scope]
`

// ingressControllerConditionMetricConfig is the StateSet metric appended to the
// IngressController resource for each ingressControllerConditionMetrics entry.
// Arguments: the metric name without the metricNamePrefix, then the condition
// type. A condition that is not present yields no series rather than zeros.
const ingressControllerConditionMetricConfig = `    - name: "%[1]s"
      help: "IngressController %[2]s condition"
      each:
        type: StateSet
        stateSet:
          path: [status, conditions, "[type=%[2]s]", status]
          labelName: status
          list: ["True", "False", "Unknown"]
`

// customResourceStateConfig is the KSM custom resource state configuration:
// the IngressController info metric followed by one StateSet metric per
// ingressControllerConditionMetrics entry.
var customResourceStateConfig = buildCustomResourceStateConfig()

func buildCustomResourceStateConfig() string {
	var b strings.Builder
	b.WriteString(ingressControllerResourceConfig)
	for _, m := range ingressControllerConditionMetrics {
		name := strings.TrimPrefix(m.metricName, ingressControllerMetricNamePrefix+"_")
		fmt.Fprintf(&b, ingressControllerConditionMetricConfig, name, m.conditionType)
	}
	return b.String()
}

func buildConfigMap(namespace string, ownerRef metav1.OwnerReference) *coreac.ConfigMapApplyConfiguration {
	return coreac.ConfigMap(configMapName, namespace).
		WithLabels(map[string]string{labelApp: resourceName}).
		WithOwnerReferences(metaac.OwnerReference().
			WithAPIVersion(ownerRef.APIVersion).
			WithKind(ownerRef.Kind).
			WithName(ownerRef.Name).
			WithUID(ownerRef.UID)).
		WithData(map[string]string{
			"config.yaml": customResourceStateConfig,
		})
}

func buildDeployment(namespace, ksmImage, kubeconfigSecretName, kubeconfigKey string, ownerRef metav1.OwnerReference) *appsac.DeploymentApplyConfiguration {
	return appsac.Deployment(resourceName, namespace).
		WithLabels(map[string]string{labelApp: resourceName}).
		WithOwnerReferences(metaac.OwnerReference().
			WithAPIVersion(ownerRef.APIVersion).
			WithKind(ownerRef.Kind).
			WithName(ownerRef.Name).
			WithUID(ownerRef.UID)).
		WithSpec(appsac.DeploymentSpec().
			WithReplicas(1).
			WithSelector(metaac.LabelSelector().
				WithMatchLabels(map[string]string{labelApp: resourceName})).
			WithTemplate(coreac.PodTemplateSpec().
				WithLabels(map[string]string{labelApp: resourceName}).
				WithSpec(coreac.PodSpec().
					WithContainers(coreac.Container().
						WithName("kube-state-metrics").
						WithImage(ksmImage).
						WithArgs(
							"--resources=nodes",
							"--namespaces=openshift-ingress-operator",
							"--kubeconfig=/opt/k8s/.kube/config",
							"--metric-allowlist="+strings.Join(metricAllowlist(), ","),
							"--custom-resource-state-config-file=/etc/customresourcestate/config.yaml",
						).
						WithPorts(
							coreac.ContainerPort().
								WithName("http-metrics").
								WithContainerPort(8080).
								WithProtocol(corev1.ProtocolTCP),
							coreac.ContainerPort().
								WithName("telemetry").
								WithContainerPort(8081).
								WithProtocol(corev1.ProtocolTCP),
						).
						WithLivenessProbe(coreac.Probe().
							WithHTTPGet(coreac.HTTPGetAction().
								WithPath("/livez").
								WithPort(intstr.FromString("http-metrics"))).
							WithInitialDelaySeconds(5).
							WithTimeoutSeconds(5)).
						WithReadinessProbe(coreac.Probe().
							WithHTTPGet(coreac.HTTPGetAction().
								WithPath("/readyz").
								WithPort(intstr.FromString("telemetry"))).
							WithInitialDelaySeconds(5).
							WithTimeoutSeconds(5)).
						WithResources(coreac.ResourceRequirements().
							WithRequests(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("10m"),
								corev1.ResourceMemory: resource.MustParse("64Mi"),
							}).
							WithLimits(corev1.ResourceList{
								corev1.ResourceMemory: resource.MustParse("256Mi"),
							})).
						WithVolumeMounts(
							coreac.VolumeMount().
								WithName("kubeconfig").
								WithMountPath("/opt/k8s/.kube").
								WithReadOnly(true),
							coreac.VolumeMount().
								WithName("crs-config").
								WithMountPath("/etc/customresourcestate").
								WithReadOnly(true),
						).
						WithSecurityContext(coreac.SecurityContext().
							WithRunAsNonRoot(true).
							WithAllowPrivilegeEscalation(false).
							WithReadOnlyRootFilesystem(true).
							WithSeccompProfile(coreac.SeccompProfile().
								WithType(corev1.SeccompProfileTypeRuntimeDefault)).
							WithCapabilities(coreac.Capabilities().
								WithDrop(corev1.Capability("ALL"))))).
					WithAutomountServiceAccountToken(false).
					WithVolumes(
						coreac.Volume().
							WithName("kubeconfig").
							WithSecret(coreac.SecretVolumeSource().
								WithSecretName(kubeconfigSecretName).
								WithItems(coreac.KeyToPath().
									WithKey(kubeconfigKey).
									WithPath("config"))),
						coreac.Volume().
							WithName("crs-config").
							WithConfigMap(coreac.ConfigMapVolumeSource().
								WithName(configMapName)),
					).
					WithSecurityContext(coreac.PodSecurityContext().
						WithRunAsNonRoot(true).
						WithRunAsUser(65534).
						WithRunAsGroup(65534).
						WithFSGroup(65534).
						WithSeccompProfile(coreac.SeccompProfile().
							WithType(corev1.SeccompProfileTypeRuntimeDefault))))))
}

func buildService(namespace string, ownerRef metav1.OwnerReference) *coreac.ServiceApplyConfiguration {
	return coreac.Service(resourceName, namespace).
		WithLabels(map[string]string{labelApp: resourceName}).
		WithOwnerReferences(metaac.OwnerReference().
			WithAPIVersion(ownerRef.APIVersion).
			WithKind(ownerRef.Kind).
			WithName(ownerRef.Name).
			WithUID(ownerRef.UID)).
		WithSpec(coreac.ServiceSpec().
			WithPorts(
				coreac.ServicePort().
					WithName("http-metrics").
					WithPort(8080).
					WithTargetPort(intstr.FromString("http-metrics")).
					WithProtocol(corev1.ProtocolTCP),
				coreac.ServicePort().
					WithName("telemetry").
					WithPort(8081).
					WithTargetPort(intstr.FromString("telemetry")).
					WithProtocol(corev1.ProtocolTCP),
			).
			WithSelector(map[string]string{labelApp: resourceName}))
}

// clusterIdentity is the cluster identity attached at scrape time to the
// IngressController condition metrics. An empty value is unknown and its label
// is not set.
type clusterIdentity struct {
	// clusterID is the HostedControlPlane spec.clusterID, set as clusterIDLabel.
	clusterID string
	// resourceID is the cluster's Azure resource ID, set as resourceIDLabel.
	resourceID string
}

// identityMetricRelabelConfigs returns the metric relabelings that set the
// cluster identity labels on the IngressController condition metrics, and on no
// other metric family. The rule for a label is omitted when its value is empty.
func identityMetricRelabelConfigs(identity clusterIdentity) []monitoringv1.RelabelConfig {
	var rules []monitoringv1.RelabelConfig
	for _, label := range []struct{ name, value string }{
		{name: clusterIDLabel, value: identity.clusterID},
		{name: resourceIDLabel, value: identity.resourceID},
	} {
		if label.value == "" {
			continue
		}
		rules = append(rules, monitoringv1.RelabelConfig{
			SourceLabels: []monitoringv1.LabelName{"__name__"},
			Regex:        ingressControllerConditionMetricsRegex(),
			TargetLabel:  label.name,
			Replacement:  ptr.To(literalRelabelReplacement(label.value)),
			Action:       "replace",
		})
	}
	return rules
}

// literalRelabelReplacement escapes value for use as a relabel replacement.
// Prometheus expands $-references (regex capture groups) in replacements, and
// $$ stands for a literal $.
func literalRelabelReplacement(value string) string {
	return strings.ReplaceAll(value, "$", "$$")
}

// buildServiceMonitor returns an unstructured ServiceMonitor because the
// monitoring CRDs (monitoring.coreos.com and its AMA azmonitoring.coreos.com
// mirror) have no typed apply configurations. The apiGroup is configurable so
// that in AMA mode the monitor is emitted directly as the azmonitoring type AMA
// discovers, rather than being created as monitoring.coreos.com and translated.
// The identity labels are added only to the IngressController condition metrics
// (see identityMetricRelabelConfigs).
func buildServiceMonitor(namespace, apiGroup string, identity clusterIdentity, ownerRef metav1.OwnerReference) (*unstructured.Unstructured, error) {
	sm := &monitoringv1.ServiceMonitor{
		TypeMeta: metav1.TypeMeta{
			APIVersion: apiGroup + "/v1",
			Kind:       "ServiceMonitor",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            resourceName,
			Namespace:       namespace,
			Labels:          map[string]string{labelApp: resourceName},
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
		Spec: monitoringv1.ServiceMonitorSpec{
			Endpoints: []monitoringv1.Endpoint{
				{
					Port:     "http-metrics",
					Interval: "30s",
					// Target relabeling (relabel_configs) applies to every series the
					// target emits, including the synthetic per-target series (up,
					// scrape_*). The routing label must live here so up carries it and
					// survives the HCP data collection rule's labelIncludeFilter; set via
					// MetricRelabelConfigs it would be absent from up and dropped.
					RelabelConfigs: []monitoringv1.RelabelConfig{
						{
							TargetLabel: "microsoft_metrics_include_label",
							Replacement: ptr.To("hcp"),
							Action:      "replace",
						},
					},
					MetricRelabelConfigs: append([]monitoringv1.RelabelConfig{
						{
							TargetLabel: "hostedcontrolplane",
							Replacement: ptr.To(namespace),
							Action:      "replace",
						},
						{
							// exported_namespace exists only on scraped KSM samples, not
							// on synthetic series, so this rename stays metric-level.
							SourceLabels: []monitoringv1.LabelName{"exported_namespace"},
							TargetLabel:  "namespace",
							Regex:        "(.+)",
							Action:       "replace",
						},
					}, identityMetricRelabelConfigs(identity)...),
				},
			},
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{labelApp: resourceName},
			},
			NamespaceSelector: monitoringv1.NamespaceSelector{
				MatchNames: []string{namespace},
			},
		},
	}

	data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(sm)
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: data}, nil
}
