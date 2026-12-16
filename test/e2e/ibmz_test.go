package e2e

// ibmz_test.go contains IBM Z coverage for the CROO e2e suite.
//
// TestIBMZCPURequestToRequestPercentNoCPULimit is s390x hardware-gated: it calls
// t.Skip when no schedulable s390x node is present. It verifies admission mutation
// AND that the pod actually reaches Running on a real s390x node. The general
// cpuRequestToRequestPercent mutation math is already covered by
// TestClusterResourceOverrideAdmissionWithCPURequestToRequestPercent in e2e_test.go;
// the unique value here is real IFL hardware execution and the full annotation contract.
//
// TestIBMZCPURequestToRequestPercentOverwritesLimitBasedRequest and
// TestIBMZResourceOverrideConflictEmitsWarningEventOnLoser cover scenarios not
// present in e2e_test.go. Their assertions are architecture-independent, so unlike
// the test above they are not skipped on amd64-only clusters. They do pin to a real
// s390x node when the cluster has one, so IBM Z coverage is exercised where available.

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1 "github.com/openshift/cluster-resource-override-admission-operator/pkg/apis/autoscaling/v1"
	operatorv1 "github.com/openshift/cluster-resource-override-admission-operator/pkg/apis/operator/v1"
	"github.com/openshift/cluster-resource-override-admission-operator/test/helper"
)

const s390xArch = "s390x"

// s390xTestImage is the container image used by IBM Z e2e test pods.
const s390xTestImage = "registry.access.redhat.com/ubi9/httpd-24:latest"

func s390xContainer(name string, requirements corev1.ResourceRequirements) corev1.Container {
	return corev1.Container{
		Name:      name,
		Image:     s390xTestImage,
		Resources: requirements,
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: new(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			RunAsNonRoot:             new(true),
			SeccompProfile:           &corev1.SeccompProfile{Type: "RuntimeDefault"},
		},
	}
}

// pinToS390xIfAvailable pins the pod to a schedulable s390x node when the
// cluster has one, so the test runs on real IBM Z hardware where available.
// On clusters without s390x nodes it is a no-op: the admission logic under test
// is architecture-independent and still runs.
func pinToS390xIfAvailable(t *testing.T, client *helper.Client, spec *corev1.PodSpec) {
	t.Helper()
	if helper.HasNodesWithArch(t, client.Kubernetes, s390xArch) {
		spec.NodeSelector = map[string]string{corev1.LabelArchStable: s390xArch}
	}
}

// TestIBMZCPURequestToRequestPercentNoCPULimit verifies the full contract for the
// standard IBM Z workload pattern: a pod with a CPU request and no CPU limit.
//
//  1. Admission mutation: cpuRequestToRequestPercent=50 scales 1000m → 500m.
//  2. No CPU limit is fabricated by the webhook (IBM Z workloads must not have
//     limits injected — see docs on IFL scheduling).
//  3. The original 1000m request is preserved in the per-container annotation so
//     a later webhook reinvocation cannot compound the scaling.
//  4. The pod is scheduled and reaches Running on a real s390x node, confirming
//     the mutated spec is accepted by the s390x kubelet/runtime.
//
// Skipped on clusters without schedulable s390x nodes.
func TestIBMZCPURequestToRequestPercentNoCPULimit(t *testing.T) {
	client := helper.NewClient(t, options.config)

	if !helper.HasNodesWithArch(t, client.Kubernetes, s390xArch) {
		t.Skipf("no schedulable s390x nodes in this cluster — skipping IBM Z real-hardware test " +
			"(mutation math covered by TestClusterResourceOverrideAdmissionWithCPURequestToRequestPercent)")
	}

	f := &helper.PreCondition{Client: client.Kubernetes}
	f.MustHaveAdmissionRegistrationV1(t)

	override := operatorv1.PodResourceOverride{
		Spec: operatorv1.PodResourceOverrideSpec{
			CPURequestToRequestPercent: 50,
		},
	}
	current, changed := helper.EnsureAdmissionWebhook(t, client.Operator, "cluster", override, nil)
	defer helper.RemoveAdmissionWebhook(t, client.Operator, current.GetName())
	helper.Wait(t, client.Operator, "cluster", helper.GetAvailableConditionFunc(current, changed))

	ns, disposer := helper.NewNamespace(t, client.Kubernetes, "ibmz-e2e", true)
	defer disposer.Dispose()

	spec := corev1.PodSpec{
		NodeSelector: map[string]string{"kubernetes.io/arch": s390xArch},
		Containers: []corev1.Container{
			s390xContainer("app", corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("1000m"),
				},
			}),
		},
	}

	t.Log("submitting pod pinned to s390x node — verifying admission mutation and real IBM Z execution")
	resourceWant := map[string]corev1.ResourceRequirements{
		"app": {
			Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("500m"),
			},
		},
	}
	// Retry until the webhook config has propagated to all operand replicas.
	podGot, _, podDisposer := helper.EventuallyMustMatchPodMutation(t, client.Kubernetes, ns.GetName(),
		helper.PodTemplate{Spec: spec}, resourceWant, nil)
	defer podDisposer.Dispose()

	// 1. No CPU limit must have been injected — cpuRequestToRequestPercent must
	//    not fabricate a limit when none was submitted.
	require.NotContains(t, podGot.Spec.Containers[0].Resources.Limits, corev1.ResourceCPU,
		"webhook must not inject a CPU limit when the submitted pod had none")

	// 2. Original request annotation must exist and carry the pre-mutation value.
	const annotationKey = "clusterresourceoverrides.admission.autoscaling.openshift.io/original-cpu-request-app"
	require.Contains(t, podGot.Annotations, annotationKey,
		"original CPU request annotation must be present to prevent compounding on webhook reinvocation")
	originalCPU := resource.MustParse("1000m")
	require.Equal(t, originalCPU.String(), podGot.Annotations[annotationKey],
		"annotation must record the original 1000m request, not the mutated 500m value")

	// 3. Pod must reach Running on an s390x node — confirms the mutated spec is
	//    accepted by the real s390x kubelet and container runtime.
	nodeName := helper.WaitForPodRunningOnNode(t, client.Kubernetes, ns.GetName(), podGot.Name)
	nodeCtx, nodeCancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer nodeCancel()
	node, err := client.Kubernetes.CoreV1().Nodes().Get(nodeCtx, nodeName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, s390xArch, node.Labels["kubernetes.io/arch"],
		"pod must have run on an s390x node, not %s", nodeName)
}

// TestIBMZCPURequestToRequestPercentOverwritesLimitBasedRequest covers a profile
// that configures both cpuRequestToLimitPercent and cpuRequestToRequestPercent
// together. cpuRequestToRequestPercent always runs last and overwrites the result
// of cpuRequestToLimitPercent, deriving from the pod's original CPU request
// (preserved via annotation) rather than the intermediate value already written.
func TestIBMZCPURequestToRequestPercentOverwritesLimitBasedRequest(t *testing.T) {
	client := helper.NewClient(t, options.config)

	f := &helper.PreCondition{Client: client.Kubernetes}
	f.MustHaveAdmissionRegistrationV1(t)

	override := operatorv1.PodResourceOverride{
		Spec: operatorv1.PodResourceOverrideSpec{
			CPURequestToLimitPercent:   25, // would set requests.cpu = 25% of the 4000m limit = 1000m
			CPURequestToRequestPercent: 50, // overwrites with 50% of the *original* 800m request = 400m
		},
	}
	current, changed := helper.EnsureAdmissionWebhook(t, client.Operator, "cluster", override, nil)
	defer helper.RemoveAdmissionWebhook(t, client.Operator, current.GetName())
	helper.Wait(t, client.Operator, "cluster", helper.GetAvailableConditionFunc(current, changed))

	ns, disposer := helper.NewNamespace(t, client.Kubernetes, "ibmz-e2e", true)
	defer disposer.Dispose()

	spec := corev1.PodSpec{
		Containers: []corev1.Container{
			s390xContainer("app", corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("800m"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("4000m"),
				},
			}),
		},
	}
	pinToS390xIfAvailable(t, client, &spec)

	resourceWant := map[string]corev1.ResourceRequirements{
		"app": {
			Limits: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("4000m"),
			},
			Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("400m"),
			},
		},
	}
	_, _, podDisposer := helper.EventuallyMustMatchPodMutation(t, client.Kubernetes, ns.GetName(),
		helper.PodTemplate{Spec: spec}, resourceWant, nil)
	defer podDisposer.Dispose()
}

// TestIBMZResourceOverrideConflictEmitsWarningEventOnLoser covers the namespace-scoped
// ResourceOverride path with explicit podSelector:
//
//  1. Two ResourceOverride objects (a-ibmz-ro and b-ibmz-ro) in the same namespace both
//     match pods with label app.kubernetes.io/name=ibmz-conflict.
//  2. For a matching pod, the lexicographically-first name (a-ibmz-ro) wins (50% ratio applied),
//     and an OverrideConflict Warning event is recorded against the loser (b-ibmz-ro) naming the winner.
//  3. Probing continues within one bounded retry until BOTH the mutation and the Warning event are observed,
//     ensuring the webhook cache has synced both objects and executed conflict resolution during admission.
//  4. A non-matching pod falls back to the cluster-wide CRO configuration (90% ratio applied)
//     without triggering namespace override conflict.
func TestIBMZResourceOverrideConflictEmitsWarningEventOnLoser(t *testing.T) {
	client := helper.NewClient(t, options.config)

	f := &helper.PreCondition{Client: client.Kubernetes}
	f.MustHaveAdmissionRegistrationV1(t)

	// Cluster-wide fallback deliberately different from either RO below (90%), to confirm
	// non-matching pods fall back to cluster-wide CRO configuration.
	override := operatorv1.PodResourceOverride{
		Spec: operatorv1.PodResourceOverrideSpec{
			CPURequestToRequestPercent: 90,
		},
	}
	current, changed := helper.EnsureAdmissionWebhook(t, client.Operator, "cluster", override, nil)
	defer helper.RemoveAdmissionWebhook(t, client.Operator, current.GetName())
	helper.Wait(t, client.Operator, "cluster", helper.GetAvailableConditionFunc(current, changed))

	ns, nsDisposer := helper.NewNamespace(t, client.Kubernetes, "ibmz-e2e", true)
	defer nsDisposer.Dispose()

	const winnerName = "a-ibmz-ro"
	const loserName = "b-ibmz-ro"
	matchLabels := map[string]string{
		"app.kubernetes.io/name": "ibmz-conflict",
	}

	winnerSpec := autoscalingv1.ResourceOverrideSpec{
		PodResourceOverride: autoscalingv1.PodResourceOverrideSpec{
			CPURequestToRequestPercent: 50,
		},
		PodSelector: &metav1.LabelSelector{
			MatchLabels: matchLabels,
		},
	}
	_, winnerDisposer := helper.CreateResourceOverride(t, client.Operator, ns.GetName(), winnerName, winnerSpec)
	defer winnerDisposer.Dispose()
	helper.WaitForResourceOverrideCondition(t, client.Operator, ns.GetName(), winnerName, helper.IsResourceOverrideValidationPassing)

	loserSpec := autoscalingv1.ResourceOverrideSpec{
		PodResourceOverride: autoscalingv1.PodResourceOverrideSpec{
			CPURequestToRequestPercent: 75,
		},
		PodSelector: &metav1.LabelSelector{
			MatchLabels: matchLabels,
		},
	}
	_, loserDisposer := helper.CreateResourceOverride(t, client.Operator, ns.GetName(), loserName, loserSpec)
	defer loserDisposer.Dispose()
	helper.WaitForResourceOverrideCondition(t, client.Operator, ns.GetName(), loserName, helper.IsResourceOverrideValidationPassing)

	spec := corev1.PodSpec{
		Containers: []corev1.Container{
			s390xContainer("app", corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("1000m"),
				},
			}),
		},
	}
	pinToS390xIfAvailable(t, client, &spec)

	// 1. Matching pod: winnerName (50%) sorts before loserName (75%) lexicographically.
	// Keep generating admission probes within one bounded retry until BOTH the expected
	// mutation (500m) and the loser's warning event have been observed.
	resourceWantWinner := map[string]corev1.ResourceRequirements{
		"app": {
			Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("500m"),
			},
		},
	}
	_, event, podDisposer := helper.EventuallyMustMatchPodMutation(
		t, client.Kubernetes, ns.GetName(), helper.PodTemplate{Spec: spec, Labels: matchLabels}, resourceWantWinner,
		&helper.WarningEvent{Reason: "OverrideConflict", InvolvedObjectName: loserName},
	)
	defer podDisposer.Dispose()

	require.Containsf(t, event.Message, winnerName, "expected the conflict event on the loser to name the winning ResourceOverride")

	// 2. Non-matching pod (different labels): should not match either ResourceOverride and
	// must fall back to the cluster-wide CRO override (90% = 900m).
	nonMatchingLabels := map[string]string{
		"app.kubernetes.io/name": "ibmz-nonmatching",
	}
	resourceWantFallback := map[string]corev1.ResourceRequirements{
		"app": {
			Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("900m"),
			},
		},
	}
	_, _, nonMatchingDisposer := helper.EventuallyMustMatchPodMutation(
		t, client.Kubernetes, ns.GetName(), helper.PodTemplate{Spec: spec, Labels: nonMatchingLabels}, resourceWantFallback, nil,
	)
	defer nonMatchingDisposer.Dispose()
}
