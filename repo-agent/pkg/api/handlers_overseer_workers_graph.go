package api

import (
	"net/http"
	"regexp"
	"time"

	"github.com/gin-gonic/gin"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

var workersGraphOverseerNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func (s *Server) getOverseerWorkersGraph(c *gin.Context) {
	name := c.Param("name")
	if !workersGraphOverseerNamePattern.MatchString(name) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid overseer name"})
		return
	}
	window := c.DefaultQuery("window", "24h")
	if _, ok := lookupWorkersGraphWindow(window); !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid window: expected 6h, 24h, or 7d"})
		return
	}

	c.Header("Cache-Control", "no-store")
	ctx := c.Request.Context()
	log := klog.FromContext(ctx)
	namespace := "overseer-" + name

	ov, err := s.K8sManager.GetOverseer(ctx, name)
	if err != nil {
		log.Error(err, "Failed to get overseer for workers graph", "overseer", name)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load overseer state"})
		return
	}
	sandboxes, err := s.K8sManager.ListSandboxes(ctx, namespace, "")
	if err != nil {
		log.Error(err, "Failed to list sandboxes for workers graph", "overseer", name)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load overseer sandboxes"})
		return
	}
	podList, err := s.K8sManager.Clientset.CoreV1().Pods(namespace).List(ctx, v1.ListOptions{})
	if err != nil {
		log.Error(err, "Failed to list pods for workers graph", "overseer", name)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load overseer pods"})
		return
	}

	diagnoser := newPodDiagnoser()
	podIP, _ := diagnoser.selectControllerPodIP(podList.Items, name)
	watchSnap := s.overseerWatchFetcher().fetchAll(ctx, name, podIP, window)

	builder := newWorkersGraphBuilder(diagnoser, newBlockerClassifier(), newFallbackTimelineBuilder())
	graph := builder.build(workersGraphInput{
		now:       time.Now().UTC(),
		name:      name,
		overseer:  ov,
		sandboxes: sandboxes.Items,
		pods:      podList.Items,
		watch:     watchSnap,
		window:    window,
	})
	c.JSON(http.StatusOK, graph)
}

func (s *Server) overseerWatchFetcher() overseerWatchFetcher {
	if s.watchClient != nil {
		return s.watchClient
	}
	return newOverseerWatchClient(nil)
}
