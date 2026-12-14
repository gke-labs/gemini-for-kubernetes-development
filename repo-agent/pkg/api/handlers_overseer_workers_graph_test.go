package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"github.com/gke-labs/gemini-for-kubernetes-development/repo-agent/pkg/auth"
	"github.com/gke-labs/gemini-for-kubernetes-development/repo-agent/pkg/k8s"
)

type stubWatchFetcher struct {
	snap       watchSnapshot
	lastPodIP  string
	lastWindow string
}

func (f *stubWatchFetcher) fetchAll(_ context.Context, _, podIP, window string) watchSnapshot {
	f.lastPodIP = podIP
	f.lastWindow = window
	return f.snap
}

func TestGetOverseerWorkersGraph(t *testing.T) {
	t.Run("rejects unauthorized user with 403", func(t *testing.T) {
		router, _ := newWorkersGraphTestRouter(watchSnapshot{syncing: true})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/overseers/kcc/workers-graph", nil)
		req.Header.Set("X-User", "alice")

		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})

	t.Run("rejects invalid window query parameter with 400", func(t *testing.T) {
		router, _ := newWorkersGraphTestRouter(watchSnapshot{syncing: true})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/overseers/kcc/workers-graph?window=99d", nil)
		req.Header.Set("X-User", "root")

		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
	})

	t.Run("returns graph payload with Cache-Control no-store and fallback timeline for admin", func(t *testing.T) {
		router, fetcher := newWorkersGraphTestRouter(watchSnapshot{
			syncing:  true,
			warnings: []string{"Watch daemon queue is temporarily unreachable."},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/overseers/kcc/workers-graph?window=6h", nil)
		req.Header.Set("X-User", "root")

		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		if fetcher.lastPodIP != "10.0.0.9" || fetcher.lastWindow != "6h" {
			t.Errorf("fetcher saw podIP=%q window=%q, want 10.0.0.9 and 6h", fetcher.lastPodIP, fetcher.lastWindow)
		}
		var got OverseerWorkersGraph
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if !got.DaemonSyncing || got.Overseer != "kcc" || got.Timeline.Window != "6h" || len(got.Timeline.Points) != 24 {
			t.Fatalf("unexpected graph response: %+v", got)
		}
	})
}

func newWorkersGraphTestRouter(snap watchSnapshot) (*gin.Engine, *stubWatchFetcher) {
	scheme := runtime.NewScheme()
	overseerGVR := schema.GroupVersionResource{Group: "overseer.gemini.google.com", Version: "v1alpha1", Resource: "overseers"}
	sandboxGVR := schema.GroupVersionResource{Group: "agents.x-k8s.io", Version: "v1alpha1", Resource: "sandboxes"}

	ov := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "overseer.gemini.google.com/v1alpha1",
			"kind":       "Overseer",
			"metadata":   map[string]any{"name": "kcc"},
			"spec":       map[string]any{"repoURL": "https://github.com/GoogleCloudPlatform/k8s-config-connector"},
		},
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		overseerGVR: "OverseerList",
		sandboxGVR:  "SandboxList",
	}, ov)

	ctrlPod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{Name: "overseer-kcc", Namespace: "overseer-kcc", Labels: map[string]string{"sandbox": "overseer-kcc"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.9"},
	}
	clientset := k8sfake.NewSimpleClientset(ctrlPod)
	manager := &k8s.Manager{Client: dyn, Clientset: clientset}

	fetcher := &stubWatchFetcher{snap: snap}
	srv := NewServer(manager, &auth.Authenticator{K8sManager: manager, AdminUsers: []string{"root"}})
	srv.watchClient = fetcher

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(auth.UserKey, c.GetHeader("X-User"))
		c.Set(auth.NamespaceKey, c.GetHeader("X-User"))
		c.Next()
	})
	group := r.Group("/api/overseers", srv.overseerAccess())
	group.GET("/:name/workers-graph", srv.getOverseerWorkersGraph)
	return r, fetcher
}
