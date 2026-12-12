package sandbox

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/clients"
	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/k8s"
)

func fakeKube(t *testing.T, ns string, objs ...*unstructured.Unstructured) *clients.KubernetesClient {
	t.Helper()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{k8s.SandboxGVR: "SandboxList", VolumeSnapshotGVR: "VolumeSnapshotList"})
	for _, o := range objs {
		if _, err := dyn.Resource(k8s.SandboxGVR).Namespace(ns).Create(context.Background(), o, metav1.CreateOptions{}); err != nil {
			t.Fatalf("seeding %s: %v", o.GetName(), err)
		}
	}
	return &clients.KubernetesClient{DynamicClient: dyn, Clientset: k8sfake.NewSimpleClientset()}
}

func TestIssueLabels(t *testing.T) {
	got := IssueLabels("open-rl", "7")
	if got[LabelRepo] != "open-rl" || got[LabelIssue] != "7" {
		t.Errorf("IssueLabels = %v", got)
	}
	if _, ok := IssueLabels("open-rl", "my-task")[LabelIssue]; ok {
		t.Error("a named task's sandbox got an issue label")
	}
	long := "_" + strings.Repeat("a", 61) + "._b"
	if v := labelValue(long); len(v) > 63 || strings.HasPrefix(v, "_") || strings.HasSuffix(v, ".") {
		t.Errorf("labelValue(%q) = %q, not a valid label value", long, v)
	}
}

// Triage and plan find the issue's sandbox by its labels, so a sandbox
// made before they existed gains them when it is reused.
func TestFixSandboxIsLabelledOnCreateAndReuse(t *testing.T) {
	ns := "u"
	old := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "agents.x-k8s.io/v1alpha1",
		"kind":       "Sandbox",
		"metadata":   map[string]interface{}{"name": "fix-open-rl-7", "namespace": ns},
		"spec":       map[string]interface{}{"replicas": int64(1)},
	}}
	kc := fakeKube(t, ns, old)
	for _, issue := range []string{"7", "8"} { // reused, created
		name, err := EnsureFixSandbox(context.Background(), kc, ns, "open-rl", issue, false, "https://github.com/o/open-rl.git", "", "", "", "", "", "", nil, nil, "")
		if err != nil {
			t.Fatalf("EnsureFixSandbox(%s): %v", issue, err)
		}
		got, err := kc.DynamicClient.Resource(k8s.SandboxGVR).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if l := got.GetLabels(); l[LabelRepo] != "open-rl" || l[LabelIssue] != issue {
			t.Errorf("%s labels = %v", name, l)
		}
		if issue == "8" && !IsIssueSandbox(got, "o", "open-rl", 8) {
			t.Errorf("IsIssueSandbox(%s) = false", name)
		}
	}
}

func TestIsIssueSandboxChecksTheRepo(t *testing.T) {
	sb := &unstructured.Unstructured{}
	sb.SetLabels(map[string]string{LabelIssue: "7"})
	sb.SetAnnotations(map[string]string{"repo": "open-rl", "cloneURL": "https://github.com/o/open-rl.git"})
	for _, c := range []struct {
		owner, repo string
		n           int
		want        bool
	}{
		{"o", "open-rl", 7, true},
		{"O", "open-rl", 7, true},
		{"other", "open-rl", 7, false},
		{"o", "open", 7, false},
		{"o", "open-rl", 8, false},
	} {
		if got := IsIssueSandbox(sb, c.owner, c.repo, c.n); got != c.want {
			t.Errorf("IsIssueSandbox(%s/%s#%d) = %v, want %v", c.owner, c.repo, c.n, got, c.want)
		}
	}
}

// A side task records its state under its own name and leaves the fix's
// last-task-* alone; the idle suspender still sees it running.
func TestSideTaskLeavesLastTaskAlone(t *testing.T) {
	ns := "u"
	sb := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "agents.x-k8s.io/v1alpha1",
		"kind":       "Sandbox",
		"metadata": map[string]interface{}{"name": "fix-open-rl-7", "namespace": ns,
			"creationTimestamp": time.Now().Add(-5 * time.Hour).Format(time.RFC3339),
			"annotations": map[string]interface{}{
				"sandbox.gemini.google.com/last-task-type":  "fix",
				"sandbox.gemini.google.com/last-task-state": "Completed",
			}},
		"spec": map[string]interface{}{"replicas": int64(1)},
	}}
	kc := fakeKube(t, ns, sb)
	ctx := context.Background()
	if err := MarkSandboxSideTaskRunning(ctx, kc, ns, "fix-open-rl-7", "triage", "gemini"); err != nil {
		t.Fatal(err)
	}
	got, _ := kc.DynamicClient.Resource(k8s.SandboxGVR).Namespace(ns).Get(ctx, "fix-open-rl-7", metav1.GetOptions{})
	a := got.GetAnnotations()
	if a["sandbox.gemini.google.com/last-task-type"] != "fix" || a["sandbox.gemini.google.com/last-task-state"] != "Completed" {
		t.Errorf("last-task-* changed: %v", a)
	}
	if a[SideTaskStateAnnotation("triage")] != "Running" {
		t.Errorf("%s = %q, want Running", SideTaskStateAnnotation("triage"), a[SideTaskStateAnnotation("triage")])
	}
	// Old timestamps, but a side task is running: not idle.
	a["sandbox.gemini.google.com/last-task-time"] = time.Now().Add(-4 * time.Hour).Format(time.RFC3339)
	got.SetAnnotations(a)
	if _, idle := idleSince(got, time.Hour, time.Now().Add(3*time.Hour)); idle {
		t.Error("idle while a side task runs")
	}

	if err := UpdateSandboxSideTaskAnnotation(ctx, kc, ns, "fix-open-rl-7", "triage", "Completed"); err != nil {
		t.Fatal(err)
	}
	got, _ = kc.DynamicClient.Resource(k8s.SandboxGVR).Namespace(ns).Get(ctx, "fix-open-rl-7", metav1.GetOptions{})
	if s := got.GetAnnotations()[SideTaskStateAnnotation("triage")]; s != "Completed" {
		t.Errorf("triage state = %q, want Completed", s)
	}
	if _, idle := idleSince(got, time.Hour, time.Now().Add(3*time.Hour)); !idle {
		t.Error("not idle after the side task finished")
	}
}

// repo-agent's board ignores sandboxes other launchers made, so when it
// reuses an issue's sandbox a hand-run triage made, it takes it over; a
// hand run never takes one from repo-agent.
func TestReusedFixSandboxLauncher(t *testing.T) {
	defer func(l string) { Launcher = l }(Launcher)
	ns := "u"
	sb := func(launcher string) *unstructured.Unstructured {
		o := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "agents.x-k8s.io/v1alpha1",
			"kind":       "Sandbox",
			"metadata":   map[string]interface{}{"name": "fix-open-rl-7", "namespace": ns},
			"spec":       map[string]interface{}{"replicas": int64(1)},
		}}
		o.SetLabels(map[string]string{LabelLauncher: launcher})
		return o
	}
	for _, c := range []struct{ had, launcher, want string }{
		{"factory", "repo-agent", "repo-agent"},
		{"repo-agent", "factory", "repo-agent"},
	} {
		kc := fakeKube(t, ns, sb(c.had))
		Launcher = c.launcher
		if _, err := EnsureFixSandbox(context.Background(), kc, ns, "open-rl", "7", false, "", "", "", "", "", "", "", nil, nil, ""); err != nil {
			t.Fatal(err)
		}
		got, _ := kc.DynamicClient.Resource(k8s.SandboxGVR).Namespace(ns).Get(context.Background(), "fix-open-rl-7", metav1.GetOptions{})
		if l := got.GetLabels()[LabelLauncher]; l != c.want {
			t.Errorf("made by %s, reused by %s: launcher = %s, want %s", c.had, c.launcher, l, c.want)
		}
	}
}

// A PR's recipes run in its fix sandbox, the one the fix that opened it
// ran in; a PR no fix opened gets a fix sandbox of its own, which is not
// an issue's.
func TestPRSandboxIsTheFixSandbox(t *testing.T) {
	ns := "u"
	prURL := "https://github.com/o/open-rl/pull/12"
	fix := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "agents.x-k8s.io/v1alpha1",
		"kind":       "Sandbox",
		"metadata": map[string]interface{}{
			"name": "fix-open-rl-7", "namespace": ns,
			"labels":      map[string]interface{}{LabelRepo: "open-rl", LabelIssue: "7", LabelPR: "12"},
			"annotations": map[string]interface{}{"repo": "open-rl", "htmlURL": prURL},
		},
		"spec": map[string]interface{}{"replicas": int64(1)},
	}}
	kc := fakeKube(t, ns, fix)
	name, err := EnsurePRSandbox(context.Background(), kc, ns, "open-rl", 12, false, "https://github.com/o/open-rl.git", prURL, "", "", "", "", "", nil, nil, "")
	if err != nil || name != "fix-open-rl-7" {
		t.Fatalf("EnsurePRSandbox(12) = %q, %v; want the fix's sandbox", name, err)
	}

	name, err = EnsurePRSandbox(context.Background(), kc, ns, "open-rl", 13, false, "https://github.com/o/open-rl.git", "https://github.com/o/open-rl/pull/13", "", "", "", "", "", nil, nil, "")
	if err != nil || name != "fix-open-rl-13" {
		t.Fatalf("EnsurePRSandbox(13) = %q, %v", name, err)
	}
	got, err := kc.DynamicClient.Resource(k8s.SandboxGVR).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if l := got.GetLabels(); l[LabelRepo] != "open-rl" || l[LabelPR] != "13" || l[LabelIssue] != "" {
		t.Errorf("labels = %v", l)
	}
	if a := got.GetAnnotations(); a["pr"] != "13" || a["htmlURL"] != "https://github.com/o/open-rl/pull/13" {
		t.Errorf("annotations = %v", a)
	}
	if again, err := PRFixSandbox(context.Background(), kc, ns, "open-rl", 13, "https://github.com/o/open-rl/pull/13"); err != nil || again != name {
		t.Errorf("PRFixSandbox(13) = %q, %v", again, err)
	}
}

// A fix sandbox carries its issue's title, made with it and kept as the
// issue's is; a PR's recipes on it leave it, and a PR's own sandbox takes
// the PR's.
func TestFixSandboxTitle(t *testing.T) {
	ns := "u"
	ctx := context.Background()
	kc := fakeKube(t, ns)
	title := func(name string) string {
		t.Helper()
		got, err := kc.DynamicClient.Resource(k8s.SandboxGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return got.GetAnnotations()[AnnotationTitle]
	}
	if _, err := EnsureFixSandbox(ctx, kc, ns, "open-rl", "7", false, "", "https://github.com/o/open-rl/issues/7", "Fix the parser", "", "", "", "", nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	if got := title("fix-open-rl-7"); got != "Fix the parser" {
		t.Errorf("made: title %q", got)
	}
	// The issue renamed: the reused sandbox follows.
	if _, err := EnsureFixSandbox(ctx, kc, ns, "open-rl", "7", false, "", "https://github.com/o/open-rl/issues/7", "Fix the parser's backoff", "", "", "", "", nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	if got := title("fix-open-rl-7"); got != "Fix the parser's backoff" {
		t.Errorf("issue renamed: title %q", got)
	}
	// Its PR's care runs there: the issue's title stays.
	if err := AliasSandboxToPR(ctx, kc, ns, "fix-open-rl-7", 12, "https://github.com/o/open-rl/pull/12"); err != nil {
		t.Fatal(err)
	}
	if name, err := EnsurePRSandbox(ctx, kc, ns, "open-rl", 12, false, "", "https://github.com/o/open-rl/pull/12", "parser: back off", "", "", "", "", nil, nil, ""); err != nil || name != "fix-open-rl-7" {
		t.Fatalf("EnsurePRSandbox(12) = %q, %v", name, err)
	}
	if got := title("fix-open-rl-7"); got != "Fix the parser's backoff" {
		t.Errorf("the PR's run replaced the issue's title: %q", got)
	}
	// A PR no fix opened: its own sandbox, the PR's title.
	if _, err := EnsurePRSandbox(ctx, kc, ns, "open-rl", 13, false, "", "https://github.com/o/open-rl/pull/13", "docs: typo", "", "", "", "", nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	if got := title("fix-open-rl-13"); got != "docs: typo" {
		t.Errorf("a PR's own sandbox: title %q", got)
	}
}

// A reused sandbox moves to the image its caller was configured with (an
// overseer pins it to its own build) before a task is handed to it: a
// suspended one wakes on it; an awake, idle one has its pod replaced,
// since agent-sandbox does not change a pod that is up. One with a task in
// flight, or made from another image, is left as it is.
func TestReusedSandboxMovesToTheCallersImage(t *testing.T) {
	const (
		ns   = "u"
		name = "fix-open-rl-7"
		repo = "ghcr.io/gke-labs/gemini-for-kubernetes-development/factory-golang"
	)
	sb := func(image string, replicas int64, state string) *unstructured.Unstructured {
		o := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "agents.x-k8s.io/v1alpha1",
			"kind":       "Sandbox",
			"metadata":   map[string]interface{}{"name": name, "namespace": ns},
			"spec": map[string]interface{}{"replicas": replicas, "podTemplate": map[string]interface{}{"spec": map[string]interface{}{
				"containers": []interface{}{map[string]interface{}{"name": "sandbox", "image": image}},
			}}},
		}}
		if state != "" {
			o.SetAnnotations(map[string]string{"sandbox.gemini.google.com/last-task-state": state})
		}
		return o
	}
	for _, c := range []struct {
		desc, image, state, configured, wantImage string
		replicas                                  int64
		wantPodGone                               bool
	}{
		{"suspended wakes on the new image", repo + ":old", "Completed", repo + ":new", repo + ":new", 0, false},
		{"awake and idle: pod replaced", repo + ":latest", "Completed", repo + ":new", repo + ":new", 1, true},
		{"a task in flight: left", repo + ":old", "Running", repo + ":new", repo + ":old", 1, false},
		{"another image: left", "registry.example/mine:1", "Completed", repo + ":new", "registry.example/mine:1", 1, false},
		{"already on it: left", repo + ":new", "Completed", repo + ":new", repo + ":new", 1, false},
		{"no configured image: left", repo + ":old", "Completed", "", repo + ":old", 1, false},
	} {
		t.Run(c.desc, func(t *testing.T) {
			kc := fakeKube(t, ns, sb(c.image, c.replicas, c.state))
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: ns, Labels: map[string]string{"sandbox": name}}}
			if c.replicas > 0 {
				if _, err := kc.Clientset.CoreV1().Pods(ns).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := EnsureFixSandbox(context.Background(), kc, ns, "open-rl", "7", false, "", "", "", c.configured, "", "", "", nil, nil, ""); err != nil {
				t.Fatal(err)
			}
			got, _ := kc.DynamicClient.Resource(k8s.SandboxGVR).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
			containers, _, _ := unstructured.NestedSlice(got.Object, "spec", "podTemplate", "spec", "containers")
			if image := containers[0].(map[string]interface{})["image"]; image != c.wantImage {
				t.Errorf("image = %v, want %s", image, c.wantImage)
			}
			if replicas, _, _ := unstructured.NestedInt64(got.Object, "spec", "replicas"); replicas != 1 {
				t.Errorf("replicas = %d, want 1 (woken)", replicas)
			}
			if c.replicas > 0 {
				_, err := kc.Clientset.CoreV1().Pods(ns).Get(context.Background(), pod.Name, metav1.GetOptions{})
				if gone := err != nil; gone != c.wantPodGone {
					t.Errorf("pod gone = %v, want %v", gone, c.wantPodGone)
				}
			}
		})
	}
}
