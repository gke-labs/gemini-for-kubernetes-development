// Copyright 2026 The Gemini For Kubernetes Development Authors.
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

package ax

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/config"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/runtime"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const (
	// LabelTurnID links an AX Task back to the overseer-ax Turn ID.
	LabelTurnID = "overseer.dev/turn-id"
	// LabelManagedBy identifies AX resources created by overseer-ax.
	LabelManagedBy = "overseer.dev/managed-by"
	// ManagedByValue is the value assigned to LabelManagedBy.
	ManagedByValue = "overseer-ax"

	maxDNSNameLen      = 63
	listPageSize       = 1000
	maxListRecvMsgSize = 64 << 20
	wrapCommand        = "overseer-wrap"
)

var _ runtime.Executor = (*Executor)(nil)

// Option configures an Executor.
type Option func(*Executor)

// WithClock overrides the clock used for daily workspace rotation names.
func WithClock(fn func() time.Time) Option {
	return func(e *Executor) {
		if fn != nil {
			e.now = fn
		}
	}
}

// WithDialOptions appends extra gRPC dial options when connecting to ax-server.
func WithDialOptions(opts ...grpc.DialOption) Option {
	return func(e *Executor) {
		e.dialOpts = append(e.dialOpts, opts...)
	}
}

// Executor implements runtime.Executor against the AX v1alpha1 gRPC API.
type Executor struct {
	cfg      config.AXConfig
	client   v1alpha1.AXClient
	conn     *grpc.ClientConn
	now      func() time.Time
	dialOpts []grpc.DialOption
}

// New connects to cfg.ServerAddr over plaintext gRPC (h2c, as served by AX v0.4.0
// inside the cluster) and returns a ready Executor.
func New(cfg config.AXConfig, opts ...Option) (*Executor, error) {
	rawAddr := strings.TrimSpace(cfg.ServerAddr)
	if rawAddr == "" {
		return nil, fmt.Errorf("ax server_addr is required")
	}
	if strings.HasPrefix(strings.ToLower(rawAddr), "https://") {
		return nil, fmt.Errorf("ax server_addr %q uses https://, but TLS is not supported (only plaintext h2c/http:// is supported)", cfg.ServerAddr)
	}
	e := newBase(cfg, opts...)
	target := strings.TrimPrefix(rawAddr, "http://")

	dialOpts := append([]grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}, e.dialOpts...)
	conn, err := grpc.NewClient(target, dialOpts...)
	if err != nil {
		return nil, fmt.Errorf("dial ax-server %q: %w", target, err)
	}
	e.conn = conn
	e.client = v1alpha1.NewAXClient(conn)
	return e, nil
}

// NewWithClient constructs an Executor backed by a caller-supplied AXClient (for tests).
func NewWithClient(cfg config.AXConfig, client v1alpha1.AXClient, opts ...Option) *Executor {
	e := newBase(cfg, opts...)
	e.client = client
	return e
}

func newBase(cfg config.AXConfig, opts ...Option) *Executor {
	if cfg.Atespace == "" {
		cfg.Atespace = v1alpha1.DefaultAtespace
	}
	e := &Executor{
		cfg: cfg,
		now: time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

// Close releases the underlying gRPC connection if owned by this Executor.
func (e *Executor) Close() error {
	if e.conn == nil {
		return nil
	}
	return e.conn.Close()
}

// WorkspaceName returns the DNS-safe AX Workspace name for spec on the current
// rotation date. It includes a short hash of the workspace's image and setup
// inputs so updating the runner image or setup config immediately rolls over
// to a fresh pre-warmed workspace rather than reusing a stale snapshot.
func (e *Executor) WorkspaceName(spec runtime.WorkspaceSpec) string {
	suffix := sanitizeDNS(e.cfg.WorkspaceRotateAt)
	if suffix == "" {
		suffix = e.now().UTC().Format("20060102")
	}
	slug := sanitizeDNS(spec.Repo.Slug())
	if slug == "" {
		slug = "repo"
	}
	tail := workspaceSpecHash(spec) + "-" + suffix
	const prefix = "ws-"
	maxSlug := maxDNSNameLen - len(prefix) - 1 - len(tail)
	if maxSlug < 1 {
		return truncateDNSWithHash(prefix+slug+"-"+tail, maxDNSNameLen)
	}
	if len(slug) > maxSlug {
		slug = truncateDNSWithHash(slug, maxSlug)
	}
	return prefix + slug + "-" + tail
}

func workspaceSpecHash(spec runtime.WorkspaceSpec) string {
	h := sha256.New()
	writeField := func(s string) {
		fmt.Fprintf(h, "%d:%s\n", len(s), s)
	}
	writeField(spec.Image)
	writeField(spec.CloneURL)
	if spec.CloneURL != "" {
		ref := spec.DefaultBranch
		if ref == "" {
			ref = "main"
		}
		writeField(ref)
	} else {
		writeField("")
	}
	writeField(spec.SetupGateway)
	fmt.Fprintf(h, "%d\n", len(spec.SetupCommands))
	for _, cmd := range spec.SetupCommands {
		writeField(cmd)
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:4])
}

// TaskName returns the DNS-safe AX Task name for turnID (<= 63 chars).
func TaskName(turnID string) string {
	const prefix = "task-"
	clean := sanitizeDNS(turnID)
	if clean == "" {
		clean = shortHash(turnID)
	}
	maxBody := maxDNSNameLen - len(prefix)
	if len(clean) > maxBody {
		clean = truncateDNSWithHash(turnID, maxBody)
	}
	return prefix + clean
}

// EnsureWorkspace returns an existing pre-warmed Workspace for spec.Repo or creates one
// with depth=0 (full clone into ".") so git diff/rebase never hit shallow-clone errors.
func (e *Executor) EnsureWorkspace(ctx context.Context, spec runtime.WorkspaceSpec) (string, error) {
	name := e.WorkspaceName(spec)
	ws, err := e.client.GetWorkspace(ctx, &v1alpha1.GetWorkspaceRequest{
		Atespace: e.cfg.Atespace,
		Name:     name,
	})
	if err == nil {
		switch ws.GetStatus().GetPhase() {
		case v1alpha1.WorkspacePhaseFailed:
			return "", fmt.Errorf("workspace %q failed setup: %s", name, ws.GetStatus().GetLastSetupError())
		case v1alpha1.WorkspacePhasePreparing:
			// Not yet ready; fall through to CreateWorkspace so AX handles it idempotently.
		default:
			return name, nil
		}
	} else if status.Code(err) != codes.NotFound {
		return "", fmt.Errorf("get workspace %q: %w", name, err)
	}

	wsSpec := &v1alpha1.WorkspaceSpec{}
	if spec.Image != "" {
		wsSpec.Profile = &v1alpha1.Profile{
			Image: spec.Image,
			// agy-cli requires >= 2Gi RAM (4Gi recommended); AX default 512Mi is too small.
			Resources: &v1alpha1.ResourcesSpec{
				Limits: &v1alpha1.ResourceList{
					Cpu:    "2",
					Memory: "4Gi",
				},
			},
		}
	}

	setup := &v1alpha1.WorkspaceSetup{}
	hasSetup := false
	if spec.CloneURL != "" {
		ref := spec.DefaultBranch
		if ref == "" {
			ref = "main"
		}
		setup.Git = []*v1alpha1.GitRepo{
			{
				Name: spec.Repo.Name,
				Repo: spec.CloneURL,
				// Explicit "." clones directly into /workspace rather than /workspace/<repo>.
				Dir:   ".",
				Depth: 0,
				Ref:   ref,
			},
		}
		hasSetup = true
	}
	if len(spec.SetupCommands) > 0 {
		setup.Commands = append([]string(nil), spec.SetupCommands...)
		hasSetup = true
	}
	if spec.SetupGateway != "" {
		setup.Gateway = &v1alpha1.GatewayRef{Name: spec.SetupGateway}
		hasSetup = true
	}
	if hasSetup {
		wsSpec.Setup = setup
	}

	_, err = e.client.CreateWorkspace(ctx, &v1alpha1.CreateWorkspaceRequest{
		Workspace: &v1alpha1.Workspace{
			ApiVersion: v1alpha1.APIVersion,
			Kind:       v1alpha1.KindWorkspace,
			Metadata: &v1alpha1.ObjectMeta{
				Name:     name,
				Atespace: e.cfg.Atespace,
				Labels: map[string]string{
					LabelManagedBy: ManagedByValue,
				},
			},
			Spec: wsSpec,
		},
	})
	if err != nil {
		return "", fmt.Errorf("create workspace %q: %w", name, err)
	}
	return name, nil
}

// Start creates an AX Task (omitting spec.profile so AX hits the pre-warmed Workspace
// snapshot) and resumes it because AX tasks start SUSPENDED.
func (e *Executor) Start(ctx context.Context, req runtime.RunRequest) (string, error) {
	if req.TurnID == "" {
		return "", fmt.Errorf("turn_id is required")
	}
	name := TaskName(req.TurnID)

	labels := make(map[string]string, len(req.Labels)+2)
	maps.Copy(labels, req.Labels)
	labels[LabelManagedBy] = ManagedByValue
	labels[LabelTurnID] = req.TurnID

	callbackURL := req.CallbackURL
	if callbackURL == "" {
		callbackURL = e.cfg.CallbackURL
	}
	env := []*v1alpha1.EnvVar{
		{Name: "OVERSEER_TURN_ID", Value: req.TurnID},
		{Name: "OVERSEER_CALLBACK_URL", Value: callbackURL},
	}
	if req.TurnToken != "" {
		// Single-use per-turn fallback token when Substrate actorJwt is not wired.
		// Passing it via Task.Spec.Env only isolates across sandboxes/pods (not against
		// a compromised agent in the same sandbox or AX GetTask readers).
		// Never place GitHub or LLM credentials in spec.env.
		env = append(env, &v1alpha1.EnvVar{Name: "OVERSEER_TURN_TOKEN", Value: req.TurnToken})
	}

	// Intentionally leave Profile nil so AX inherits the bound Workspace's profile
	// and starts warm from its pre-warmed snapshot.
	taskSpec := &v1alpha1.TaskSpec{
		Commands:  []string{wrapCommand},
		Env:       env,
		Debug:     req.Debug,
		SessionId: req.SessionID,
	}
	if req.WorkspaceName != "" {
		taskSpec.Workspace = &v1alpha1.WorkspaceRef{Name: req.WorkspaceName}
	}
	if req.GatewayName != "" {
		taskSpec.Gateway = &v1alpha1.GatewayRef{Name: req.GatewayName}
	}

	_, err := e.client.CreateTask(ctx, &v1alpha1.CreateTaskRequest{
		Task: &v1alpha1.Task{
			ApiVersion: v1alpha1.APIVersion,
			Kind:       v1alpha1.KindTask,
			Metadata: &v1alpha1.ObjectMeta{
				Name:     name,
				Atespace: e.cfg.Atespace,
				Labels:   labels,
			},
			Spec: taskSpec,
		},
	})
	if err != nil {
		return "", fmt.Errorf("create task %q: %w", name, err)
	}

	if _, err := e.client.ResumeTask(ctx, &v1alpha1.ResumeTaskRequest{
		Atespace: e.cfg.Atespace,
		Name:     name,
	}); err != nil {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		_ = e.Delete(delCtx, name)
		cancel()
		return "", fmt.Errorf("resume task %q: %w", name, err)
	}
	return name, nil
}

// Status maps the AX Task state to runtime.RunStatus.
func (e *Executor) Status(ctx context.Context, externalID string) (runtime.RunStatus, error) {
	task, err := e.client.GetTask(ctx, &v1alpha1.GetTaskRequest{
		Atespace: e.cfg.Atespace,
		Name:     externalID,
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return runtime.RunMissing, nil
		}
		return "", fmt.Errorf("get task %q: %w", externalID, err)
	}
	switch task.GetStatus().GetState() {
	case v1alpha1.TaskState_TASK_STATE_CRASHED:
		return runtime.RunCrashed, nil
	case v1alpha1.TaskState_TASK_STATE_RUNNING:
		return runtime.RunRunning, nil
	default:
		return runtime.RunPending, nil
	}
}

// ListActive paginates ListTasks with PageSize=1000 and a 64 MiB recv limit,
// returning non-deleting tasks managed by overseer-ax that carry LabelTurnID.
func (e *Executor) ListActive(ctx context.Context) ([]runtime.ActiveRun, error) {
	var (
		runs      []runtime.ActiveRun
		pageToken string
	)
	for {
		resp, err := e.client.ListTasks(
			ctx,
			&v1alpha1.ListTasksRequest{
				Atespace:  e.cfg.Atespace,
				PageSize:  listPageSize,
				PageToken: pageToken,
			},
			grpc.MaxCallRecvMsgSize(maxListRecvMsgSize),
		)
		if err != nil {
			return nil, fmt.Errorf("list tasks: %w", err)
		}
		for _, task := range resp.GetTasks() {
			if task == nil {
				continue
			}
			meta := task.GetMetadata()
			if meta.GetDeleteTime() != nil || task.GetStatus().GetState() == v1alpha1.TaskState_TASK_STATE_DELETING {
				continue
			}
			labels := meta.GetLabels()
			if labels[LabelManagedBy] != ManagedByValue {
				continue
			}
			turnID := labels[LabelTurnID]
			if turnID == "" {
				continue
			}
			var createdAt time.Time
			if ts := meta.GetCreateTime(); ts != nil {
				createdAt = ts.AsTime()
			}
			runs = append(runs, runtime.ActiveRun{
				ExternalID: meta.GetName(),
				TurnID:     turnID,
				CreatedAt:  createdAt,
			})
		}
		next := resp.GetNextPageToken()
		if next == "" || next == pageToken {
			break
		}
		pageToken = next
	}
	return runs, nil
}

// Delete removes the AX Task, ignoring NotFound.
func (e *Executor) Delete(ctx context.Context, externalID string) error {
	_, err := e.client.DeleteTask(ctx, &v1alpha1.DeleteTaskRequest{
		Atespace: e.cfg.Atespace,
		Name:     externalID,
	})
	if err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("delete task %q: %w", externalID, err)
	}
	return nil
}

// Suspend pauses the AX Task.
func (e *Executor) Suspend(ctx context.Context, externalID string) error {
	_, err := e.client.SuspendTask(ctx, &v1alpha1.SuspendTaskRequest{
		Atespace: e.cfg.Atespace,
		Name:     externalID,
	})
	if err != nil {
		return fmt.Errorf("suspend task %q: %w", externalID, err)
	}
	return nil
}

func sanitizeDNS(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	b.Grow(len(s))
	prevDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func truncateDNS(s string, maxLen int) string {
	if len(s) <= maxLen {
		return strings.Trim(s, "-")
	}
	return strings.TrimRight(s[:maxLen], "-")
}

func truncateDNSWithHash(raw string, maxLen int) string {
	h := shortHash(raw)
	if maxLen <= len(h) {
		return h[:maxLen]
	}
	if maxLen == len(h)+1 {
		return h
	}
	clean := sanitizeDNS(raw)
	head := truncateDNS(clean, maxLen-len(h)-1)
	if head == "" {
		return h
	}
	return head + "-" + h
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}
