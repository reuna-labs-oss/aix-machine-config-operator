// Package policycheck evaluates manifests/12-aix-pod-admission-policy.yaml with
// the kube-apiserver's own ValidatingAdmissionPolicy engine against a table of
// OpenShift-shaped pods, without a cluster. It is a module of its own because
// AMCO does not vendor k8s.io/apiserver:
//
//	make policy-test
package policycheck

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/cel/environment"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

func compile(p *admissionv1.ValidatingAdmissionPolicy) validating.Validator {
	opt := cel.OptionalVariableDeclarations{HasAuthorizer: true}
	c, err := cel.NewCompositedCompiler(environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()))
	if err != nil {
		panic(err)
	}
	var vars []cel.NamedExpressionAccessor
	for _, v := range p.Spec.Variables {
		vars = append(vars, &validating.Variable{Name: v.Name, Expression: v.Expression})
	}
	c.CompileAndStoreVariables(vars, opt, environment.StoredExpressions)
	var mcs []cel.ExpressionAccessor
	for i := range p.Spec.MatchConditions {
		mcs = append(mcs, (*matchconditions.MatchCondition)(&p.Spec.MatchConditions[i]))
	}
	matcher := matchconditions.NewMatcher(c.CompileCondition(mcs, opt, environment.StoredExpressions), p.Spec.FailurePolicy, "policy", "validate", p.Name)
	var vals []cel.ExpressionAccessor
	for _, v := range p.Spec.Validations {
		vals = append(vals, &validating.ValidationCondition{Expression: v.Expression, Message: v.Message})
	}
	msgs := make([]cel.ExpressionAccessor, len(vals))
	return validating.NewValidator(c.CompileCondition(vals, opt, environment.StoredExpressions), matcher, c.CompileCondition(nil, opt, environment.StoredExpressions), c.CompileCondition(msgs, cel.OptionalVariableDeclarations{}, environment.StoredExpressions), p.Spec.FailurePolicy, nil)
}

type tc struct {
	name string
	pod  *corev1.Pod
	op   admission.Operation
	sub  string
	deny string // "" = allow
}

func base(rc string) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", Annotations: map[string]string{}},
		Spec: corev1.PodSpec{
			HostNetwork: true,
			Containers: []corev1.Container{{Name: "c", Image: "x", SecurityContext: &corev1.SecurityContext{
				RunAsUser: ptr.To[int64](1000680000), AllowPrivilegeEscalation: ptr.To(false),
				Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			}}},
			SecurityContext: &corev1.PodSecurityContext{FSGroup: ptr.To[int64](1000680000), SELinuxOptions: &corev1.SELinuxOptions{Level: "s0:c26,c15"}, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		},
	}
	if rc != "" {
		p.Spec.RuntimeClassName = ptr.To(rc)
		p.Spec.NodeSelector = map[string]string{"kubernetes.io/os": "aix"}
		p.Spec.Tolerations = []corev1.Toleration{{Key: "os", Operator: corev1.TolerationOpEqual, Value: "aix", Effect: corev1.TaintEffectNoSchedule}}
		p.Annotations["openshift.io/scc"] = "aix-restricted"
	}
	return p
}

func mod(p *corev1.Pod, f func(*corev1.Pod)) *corev1.Pod { f(p); return p }

// hostPod is a pod that the aix-host class admits.
func hostPod() *corev1.Pod {
	return mod(base("aix-host"), func(p *corev1.Pod) { p.Spec.SecurityContext.RunAsGroup = ptr.To[int64](1000680000) })
}

func limits(names ...corev1.ResourceName) corev1.ResourceRequirements {
	l := corev1.ResourceList{}
	for _, n := range names {
		l[n] = resource.MustParse("1")
	}
	return corev1.ResourceRequirements{Limits: l}
}

func mount(path string) []corev1.VolumeMount {
	return []corev1.VolumeMount{{Name: "v", MountPath: path}}
}

func emptyDir(e corev1.EmptyDirVolumeSource) []corev1.Volume {
	return []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{EmptyDir: &e}}}
}

func TestAIXPodsPolicy(t *testing.T) {
	data, err := os.ReadFile("../../manifests/12-aix-pod-admission-policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	docs := bytes.Split(data, []byte("\n---\n"))
	var p admissionv1.ValidatingAdmissionPolicy
	if err := yaml.UnmarshalStrict(docs[0], &p); err != nil {
		t.Fatal(err)
	}
	v := compile(&p)
	authz := authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
		return authorizer.DecisionAllow, "", nil
	})
	sc := func(p *corev1.Pod) *corev1.SecurityContext { return p.Spec.Containers[0].SecurityContext }
	cases := []tc{
		{name: "linux pod untouched", pod: base("")},
		{name: "linux pod with privileged + no hostNetwork untouched", pod: mod(base(""), func(p *corev1.Pod) { p.Spec.HostNetwork = false; sc(p).Privileged = ptr.To(true) })},
		{name: "openshift-shaped aix-wpar pod allowed (MCS level, RuntimeDefault)", pod: base("aix-wpar")},
		{name: "aix-wpar pod with gid unset allowed", pod: base("aix-wpar")},
		{name: "aix-restricted SCC on a Linux pod denied", pod: mod(base(""), func(p *corev1.Pod) { p.Spec.HostNetwork = true; p.Annotations["openshift.io/scc"] = "aix-restricted" }), deny: "aix-restricted SCC"},
		{name: "nodeSelector aix without RuntimeClass denied", pod: mod(base(""), func(p *corev1.Pod) { p.Spec.NodeSelector = map[string]string{"kubernetes.io/os": "aix"} }), deny: "select or tolerate"},
		{name: "toleration os=aix without RuntimeClass denied", pod: mod(base(""), func(p *corev1.Pod) {
			p.Spec.Tolerations = []corev1.Toleration{{Key: "os", Value: "aix", Operator: "Equal"}}
		}), deny: "select or tolerate"},
		{name: "Windows toleration os=Windows unaffected", pod: mod(base(""), func(p *corev1.Pod) {
			p.Spec.Tolerations = []corev1.Toleration{{Key: "os", Value: "Windows", Operator: "Equal"}}
		})},
		{name: "tolerate-everything Linux DaemonSet unaffected", pod: mod(base(""), func(p *corev1.Pod) { p.Spec.Tolerations = []corev1.Toleration{{Operator: "Exists"}} })},
		{name: "aix without hostNetwork denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.HostNetwork = false }), deny: "hostNetwork"},
		{name: "aix hostPID denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.HostPID = true }), deny: "hostPID"},
		{name: "aix hostUsers false denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.HostUsers = ptr.To(false) }), deny: "hostUsers"},
		{name: "aix hostUsers true allowed", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.HostUsers = ptr.To(true) })},
		{name: "aix sysctls denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) {
			p.Spec.SecurityContext.Sysctls = []corev1.Sysctl{{Name: "net.core.somaxconn", Value: "1"}}
		}), deny: "sysctls"},
		{name: "aix pod Localhost seccomp denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) {
			p.Spec.SecurityContext.SeccompProfile = &corev1.SeccompProfile{Type: "Localhost", LocalhostProfile: ptr.To("x.json")}
		}), deny: "Localhost"},
		{name: "aix pod SELinux type denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.SecurityContext.SELinuxOptions.Type = "spc_t" }), deny: "SELinux"},
		{name: "aix pod no securityContext at all allowed", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.SecurityContext = nil; p.Spec.Containers[0].SecurityContext = nil })},
		{name: "aix privileged container denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { sc(p).Privileged = ptr.To(true) }), deny: "privileged"},
		{name: "aix privileged=false allowed", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { sc(p).Privileged = ptr.To(false) })},
		{name: "aix init container cap add denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) {
			p.Spec.InitContainers = []corev1.Container{{Name: "i", Image: "x", SecurityContext: &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"NET_ADMIN"}}}}}
		}), deny: "capabilities"},
		{name: "aix-wpar uid 0 dropping capabilities denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { sc(p).RunAsUser = ptr.To[int64](0) }), deny: "dropped for uid 0"},
		{name: "aix-wpar pod-level uid 0 dropping capabilities denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) {
			p.Spec.SecurityContext.RunAsUser = ptr.To[int64](0)
			sc(p).RunAsUser = nil
		}), deny: "dropped for uid 0"},
		{name: "aix-wpar uid 0 without dropping allowed", pod: mod(base("aix-wpar"), func(p *corev1.Pod) {
			sc(p).RunAsUser = ptr.To[int64](0)
			sc(p).Capabilities = nil
		})},
		{name: "aix-wpar dropping capabilities without a uid allowed", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { sc(p).RunAsUser = nil })},
		{name: "aix procMount Unmasked denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { pm := corev1.UnmaskedProcMount; sc(p).ProcMount = &pm }), deny: "procMount"},
		{name: "aix container AppArmor Localhost denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) {
			sc(p).AppArmorProfile = &corev1.AppArmorProfile{Type: "Localhost", LocalhostProfile: ptr.To("p")}
		}), deny: "Localhost"},
		{name: "aix container SELinux level only allowed", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { sc(p).SELinuxOptions = &corev1.SELinuxOptions{Level: "s0:c1,c2"} })},
		{name: "aix-host without runAsGroup denied", pod: base("aix-host"), deny: "runAsGroup"},
		{name: "aix-host pod-level runAsGroup allowed", pod: mod(base("aix-host"), func(p *corev1.Pod) { p.Spec.SecurityContext.RunAsGroup = ptr.To[int64](1000680000) })},
		{name: "aix-host container runAsGroup 0 denied", pod: mod(base("aix-host"), func(p *corev1.Pod) { sc(p).RunAsGroup = ptr.To[int64](0) }), deny: "runAsGroup"},
		{name: "aix-host container gid overrides pod gid 0", pod: mod(base("aix-host"), func(p *corev1.Pod) {
			p.Spec.SecurityContext.RunAsGroup = ptr.To[int64](0)
			sc(p).RunAsGroup = ptr.To[int64](5000)
		})},
		{name: "aix-host runAsUser 0 denied", pod: mod(base("aix-host"), func(p *corev1.Pod) {
			p.Spec.SecurityContext.RunAsGroup = ptr.To[int64](5)
			sc(p).RunAsUser = ptr.To[int64](0)
		}), deny: "non-zero uid"},
		{name: "aix-host no uid at all denied", pod: mod(base("aix-host"), func(p *corev1.Pod) { p.Spec.SecurityContext.RunAsGroup = ptr.To[int64](5); sc(p).RunAsUser = nil }), deny: "non-zero uid"},
		{name: "aix-host supplemental gid 0 denied", pod: mod(base("aix-host"), func(p *corev1.Pod) {
			p.Spec.SecurityContext.RunAsGroup = ptr.To[int64](5)
			p.Spec.SecurityContext.SupplementalGroups = []int64{0}
		}), deny: "fsGroup"},
		{name: "aix-wpar gid 0 allowed (WPAR has its own groups)", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { sc(p).RunAsGroup = ptr.To[int64](0) })},
		{name: "aix ephemeral privileged denied", op: admission.Update, sub: "ephemeralcontainers", pod: mod(base("aix-wpar"), func(p *corev1.Pod) {
			p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "dbg", Image: "x", SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)}}}}
		}), deny: "privileged"},
		{name: "plain UPDATE of a non-conforming pod is not re-judged", op: admission.Update, pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.HostNetwork = false })},
		{name: "aix-wpar CPU and memory limits allowed", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.Containers[0].Resources = limits("cpu", "memory") })},
		{name: "aix-host without limits allowed", pod: hostPod()},
		{name: "aix-host requests allowed", pod: mod(hostPod(), func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources = corev1.ResourceRequirements{Requests: limits("cpu", "memory").Limits}
		})},
		{name: "aix-host CPU limit denied", pod: mod(hostPod(), func(p *corev1.Pod) { p.Spec.Containers[0].Resources = limits("cpu") }), deny: "CPU and memory limits"},
		{name: "aix-host init container memory limit denied", pod: mod(hostPod(), func(p *corev1.Pod) {
			p.Spec.InitContainers = []corev1.Container{{Name: "i", Image: "x", Resources: limits("memory")}}
		}), deny: "CPU and memory limits"},
		{name: "linux pod with limits untouched", pod: mod(base(""), func(p *corev1.Pod) { p.Spec.Containers[0].Resources = limits("cpu", "memory", "ephemeral-storage") })},
		{name: "aix-wpar ephemeral-storage limit denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.Containers[0].Resources = limits("ephemeral-storage") }), deny: "ephemeral-storage"},
		{name: "aix-wpar pod-level limit denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.Resources = ptr.To(limits("memory")) }), deny: "pod as a whole"},
		{name: "aix resize denied", op: admission.Update, sub: "resize", pod: base("aix-wpar"), deny: "running AIX pod"},
		{name: "linux resize untouched", op: admission.Update, sub: "resize", pod: base("")},
		{name: "aix-host fsGroup allowed", pod: mod(hostPod(), func(p *corev1.Pod) { p.Spec.SecurityContext.FSGroup = ptr.To[int64](2000) })},
		{name: "aix-host fsGroup 0 denied", pod: mod(hostPod(), func(p *corev1.Pod) { p.Spec.SecurityContext.FSGroup = ptr.To[int64](0) }), deny: "fsGroup"},
		{name: "aix hostIPC denied", pod: mod(hostPod(), func(p *corev1.Pod) { p.Spec.HostIPC = true }), deny: "hostIPC"},
		{name: "aix hostPID false allowed", pod: mod(hostPod(), func(p *corev1.Pod) { p.Spec.HostPID = false })},
		{name: "aix shareProcessNamespace denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.ShareProcessNamespace = ptr.To(true) }), deny: "shareProcessNamespace"},
		{name: "aix shareProcessNamespace false allowed", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.ShareProcessNamespace = ptr.To(false) })},
		{name: "aix spec.os linux denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.OS = &corev1.PodOS{Name: corev1.Linux} }), deny: "spec.os"},
		{name: "aix tty denied", pod: mod(hostPod(), func(p *corev1.Pod) { p.Spec.Containers[0].TTY = true }), deny: "terminal"},
		{name: "aix ephemeral tty denied", op: admission.Update, sub: "ephemeralcontainers", pod: mod(base("aix-wpar"), func(p *corev1.Pod) {
			p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "dbg", Image: "x", TTY: true}}}
		}), deny: "terminal"},
		{name: "aix volumeDevices denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeDevices = []corev1.VolumeDevice{{Name: "v", DevicePath: "/dev/x"}}
		}), deny: "volumeDevices"},
		{name: "aix mount propagation denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeMounts = mount("/data")
			p.Spec.Containers[0].VolumeMounts[0].MountPropagation = ptr.To(corev1.MountPropagationHostToContainer)
		}), deny: "mountPropagation"},
		{name: "aix emptyDir allowed", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.Volumes = emptyDir(corev1.EmptyDirVolumeSource{}) })},
		{name: "aix emptyDir in memory denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) {
			p.Spec.Volumes = emptyDir(corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory})
		}), deny: "emptyDir"},
		{name: "aix emptyDir sizeLimit denied", pod: mod(base("aix-wpar"), func(p *corev1.Pod) {
			p.Spec.Volumes = emptyDir(corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(resource.MustParse("1Gi"))})
		}), deny: "sizeLimit"},
		{name: "aix-wpar mount below /opt allowed", pod: mod(base("aix-wpar"), func(p *corev1.Pod) { p.Spec.Containers[0].VolumeMounts = mount("/opt/app/data") })},
		{name: "aix-host mounts elsewhere allowed", pod: mod(hostPod(), func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeMounts = append(append(mount("/data"), mount("/usrdata")...), mount("/dev/shm2")...)
		})},
	}
	for _, path := range []string{"/", "/usr", "/opt/app/data", "/proc/x", "/dev", "/dev/"} {
		cases = append(cases, tc{name: "aix-host mount at " + path + " denied", pod: mod(hostPod(), func(p *corev1.Pod) { p.Spec.Containers[0].VolumeMounts = mount(path) }), deny: "share /usr, /opt and /proc"})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			op := c.op
			if op == "" {
				op = admission.Create
			}
			var old *corev1.Pod
			if op == admission.Update {
				old = c.pod.DeepCopy()
			}
			gvk := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
			gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
			attrs := admission.NewAttributesRecord(c.pod, nil, gvk, "ns", "p", gvr, c.sub, op, nil, false, &user.DefaultInfo{Name: "u"})
			if old != nil {
				attrs = admission.NewAttributesRecord(c.pod, old, gvk, "ns", "p", gvr, c.sub, op, nil, false, &user.DefaultInfo{Name: "u"})
			}
			va := &admission.VersionedAttributes{Attributes: attrs, VersionedKind: gvk, VersionedObject: c.pod}
			if old != nil {
				va.VersionedOldObject = old
			}
			res := v.Validate(context.Background(), gvr, va, nil, nil, celconfig.RuntimeCELCostBudget, authz)
			var denies []string
			for _, d := range res.Decisions {
				if d.Action != validating.ActionAdmit {
					denies = append(denies, fmt.Sprintf("[%s] %s", d.Action, d.Message))
				}
			}
			got := strings.Join(denies, " | ")
			ok := (c.deny == "" && got == "") || (c.deny != "" && strings.Contains(got, c.deny))
			if !ok {
				t.Errorf("want denial %q (empty: allowed), got %q", c.deny, got)
			}
		})
	}
}

// A mistake in a rule must not keep the rest of the cluster from starting pods:
// with failurePolicy Fail an error is a refusal. So here every rule fails.
func TestBrokenRuleOnlyConcernsAIX(t *testing.T) {
	data, err := os.ReadFile("../../manifests/12-aix-pod-admission-policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var p admissionv1.ValidatingAdmissionPolicy
	if err := yaml.UnmarshalStrict(bytes.Split(data, []byte("\n---\n"))[0], &p); err != nil {
		t.Fatal(err)
	}
	p.Spec.Validations = []admissionv1.Validation{{Expression: "object.spec.noSuchField == 1"}}
	v := compile(&p)
	authz := authorizer.AuthorizerFunc(func(context.Context, authorizer.Attributes) (authorizer.Decision, string, error) {
		return authorizer.DecisionAllow, "", nil
	})
	tolerate := func(t corev1.Toleration) *corev1.Pod {
		return mod(base(""), func(p *corev1.Pod) { p.Spec.Tolerations = []corev1.Toleration{t} })
	}
	for _, c := range []struct {
		name   string
		pod    *corev1.Pod
		refuse bool
	}{
		{"bare pod", &corev1.Pod{}, false},
		{"ordinary pod", base(""), false},
		{"other annotations, no SCC", mod(base(""), func(p *corev1.Pod) { p.Annotations["a"] = "b" }), false},
		{"other SCC", mod(base(""), func(p *corev1.Pod) { p.Annotations["openshift.io/scc"] = "privileged" }), false},
		{"other RuntimeClass", mod(base(""), func(p *corev1.Pod) { p.Spec.RuntimeClassName = ptr.To("gvisor") }), false},
		{"system pod for Linux that tolerates everything", mod(tolerate(corev1.Toleration{Operator: "Exists"}), func(p *corev1.Pod) {
			p.Spec.NodeSelector = map[string]string{"kubernetes.io/os": "linux"}
		}), false},
		{"node selector without os", mod(base(""), func(p *corev1.Pod) { p.Spec.NodeSelector = map[string]string{"x": "y"} }), false},
		{"toleration without value", tolerate(corev1.Toleration{Key: "os", Operator: "Exists"}), false},
		{"aix-wpar", &corev1.Pod{Spec: corev1.PodSpec{RuntimeClassName: ptr.To("aix-wpar")}}, true},
		{"aix-host", &corev1.Pod{Spec: corev1.PodSpec{RuntimeClassName: ptr.To("aix-host")}}, true},
		{"aix-restricted SCC", mod(base(""), func(p *corev1.Pod) { p.Annotations["openshift.io/scc"] = "aix-restricted" }), true},
		{"selects AIX", mod(base(""), func(p *corev1.Pod) { p.Spec.NodeSelector = map[string]string{"kubernetes.io/os": "aix"} }), true},
		{"tolerates AIX", tolerate(corev1.Toleration{Key: "os", Operator: "Equal", Value: "aix"}), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			gvk := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
			gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
			attrs := admission.NewAttributesRecord(c.pod, nil, gvk, "ns", "p", gvr, "", admission.Create, nil, false, &user.DefaultInfo{Name: "u"})
			res := v.Validate(context.Background(), gvr, &admission.VersionedAttributes{Attributes: attrs, VersionedKind: gvk, VersionedObject: c.pod}, nil, nil, celconfig.RuntimeCELCostBudget, authz)
			refused := false
			for _, d := range res.Decisions {
				refused = refused || d.Action != validating.ActionAdmit
			}
			if refused != c.refuse {
				t.Errorf("refused: %v, want %v (%+v)", refused, c.refuse, res.Decisions)
			}
		})
	}
}
