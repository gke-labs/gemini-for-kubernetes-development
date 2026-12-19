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
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/config"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/runtime"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type mockAXClient struct {
	v1alpha1.AXClient

	calls []string

	getWorkspaceFn    func(context.Context, *v1alpha1.GetWorkspaceRequest) (*v1alpha1.Workspace, error)
	createWorkspaceFn func(context.Context, *v1alpha1.CreateWorkspaceRequest) (*v1alpha1.Workspace, error)
	createTaskFn      func(context.Context, *v1alpha1.CreateTaskRequest) (*v1alpha1.Task, error)
	resumeTaskFn      func(context.Context, *v1alpha1.ResumeTaskRequest) (*v1alpha1.Task, error)
	getTaskFn         func(context.Context, *v1alpha1.GetTaskRequest) (*v1alpha1.Task, error)
	listTasksFn       func(context.Context, *v1alpha1.ListTasksRequest) (*v1alpha1.ListTasksResponse, error)
	deleteTaskFn      func(context.Context, *v1alpha1.DeleteTaskRequest) (*emptypb.Empty, error)
	suspendTaskFn     func(context.Context, *v1alpha1.SuspendTaskRequest) (*v1alpha1.Task, error)
}

func (m *mockAXClient) GetWorkspace(ctx context.Context, in *v1alpha1.GetWorkspaceRequest, _ ...grpc.CallOption) (*v1alpha1.Workspace, error) {
	m.calls = append(m.calls, "GetWorkspace:"+in.GetName())
	return m.getWorkspaceFn(ctx, in)
}

func (m *mockAXClient) CreateWorkspace(ctx context.Context, in *v1alpha1.CreateWorkspaceRequest, _ ...grpc.CallOption) (*v1alpha1.Workspace, error) {
	m.calls = append(m.calls, "CreateWorkspace:"+in.GetWorkspace().GetMetadata().GetName())
	return m.createWorkspaceFn(ctx, in)
}

func (m *mockAXClient) CreateTask(ctx context.Context, in *v1alpha1.CreateTaskRequest, _ ...grpc.CallOption) (*v1alpha1.Task, error) {
	m.calls = append(m.calls, "CreateTask:"+in.GetTask().GetMetadata().GetName())
	return m.createTaskFn(ctx, in)
}

func (m *mockAXClient) ResumeTask(ctx context.Context, in *v1alpha1.ResumeTaskRequest, _ ...grpc.CallOption) (*v1alpha1.Task, error) {
	m.calls = append(m.calls, "ResumeTask:"+in.GetName())
	return m.resumeTaskFn(ctx, in)
}

func (m *mockAXClient) GetTask(ctx context.Context, in *v1alpha1.GetTaskRequest, _ ...grpc.CallOption) (*v1alpha1.Task, error) {
	m.calls = append(m.calls, "GetTask:"+in.GetName())
	return m.getTaskFn(ctx, in)
}

func (m *mockAXClient) ListTasks(ctx context.Context, in *v1alpha1.ListTasksRequest, _ ...grpc.CallOption) (*v1alpha1.ListTasksResponse, error) {
	m.calls = append(m.calls, "ListTasks:"+in.GetPageToken())
	return m.listTasksFn(ctx, in)
}

func (m *mockAXClient) DeleteTask(ctx context.Context, in *v1alpha1.DeleteTaskRequest, _ ...grpc.CallOption) (*emptypb.Empty, error) {
	m.calls = append(m.calls, "DeleteTask:"+in.GetName())
	return m.deleteTaskFn(ctx, in)
}

func (m *mockAXClient) SuspendTask(ctx context.Context, in *v1alpha1.SuspendTaskRequest, _ ...grpc.CallOption) (*v1alpha1.Task, error) {
	m.calls = append(m.calls, "SuspendTask:"+in.GetName())
	return m.suspendTaskFn(ctx, in)
}

func TestEnsureWorkspace_CreateAndIdempotent(t *testing.T) {
	fixedTime := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	var created *v1alpha1.Workspace
	exists := false

	mock := &mockAXClient{
		getWorkspaceFn: func(_ context.Context, req *v1alpha1.GetWorkspaceRequest) (*v1alpha1.Workspace, error) {
			if req.GetAtespace() != "team-a" {
				t.Errorf("atespace = %q, want team-a", req.GetAtespace())
			}
			if !exists {
				return nil, status.Error(codes.NotFound, "not found")
			}
			return &v1alpha1.Workspace{
				Metadata: &v1alpha1.ObjectMeta{Name: req.GetName()},
				Status:   &v1alpha1.WorkspaceStatus{Phase: v1alpha1.WorkspacePhaseReady},
			}, nil
		},
		createWorkspaceFn: func(_ context.Context, req *v1alpha1.CreateWorkspaceRequest) (*v1alpha1.Workspace, error) {
			created = req.GetWorkspace()
			exists = true
			return created, nil
		},
	}

	ex := NewWithClient(config.AXConfig{Atespace: "team-a"}, mock, WithClock(func() time.Time { return fixedTime }))
	spec := runtime.WorkspaceSpec{
		Repo:          domain.RepoRef{Owner: "gke-labs", Name: "my_repo"},
		CloneURL:      "https://github.com/gke-labs/my_repo.git",
		DefaultBranch: "main",
		Image:         "ghcr.io/example/runner@sha256:deadbeef",
		SetupCommands: []string{"go mod download"},
		SetupGateway:  "gw-setup",
	}

	name, err := ex.EnsureWorkspace(context.Background(), spec)
	if err != nil {
		t.Fatalf("EnsureWorkspace (create): %v", err)
	}
	wantName := ex.WorkspaceName(spec)
	if name != wantName {
		t.Fatalf("name = %q, want %q", name, wantName)
	}
	if !strings.HasPrefix(name, "ws-"+spec.Repo.Slug()+"-") || !strings.HasSuffix(name, "-20261217") {
		t.Fatalf("name = %q, expected ws-%s-<hash>-20261217", name, spec.Repo.Slug())
	}
	if created == nil {
		t.Fatal("expected CreateWorkspace to be called")
	}
	if created.GetSpec().GetProfile().GetImage() != spec.Image {
		t.Errorf("profile image = %q, want %q", created.GetSpec().GetProfile().GetImage(), spec.Image)
	}
	gitRepos := created.GetSpec().GetSetup().GetGit()
	if len(gitRepos) != 1 {
		t.Fatalf("git repos len = %d, want 1", len(gitRepos))
	}
	if gitRepos[0].GetDepth() != 0 {
		t.Errorf("git depth = %d, want 0", gitRepos[0].GetDepth())
	}
	if gitRepos[0].GetDir() != "." {
		t.Errorf("git dir = %q, want '.'", gitRepos[0].GetDir())
	}
	if gitRepos[0].GetRef() != "main" {
		t.Errorf("git ref = %q, want main", gitRepos[0].GetRef())
	}
	if created.GetSpec().GetSetup().GetGateway().GetName() != "gw-setup" {
		t.Errorf("setup gateway = %q, want gw-setup", created.GetSpec().GetSetup().GetGateway().GetName())
	}
	if got := created.GetSpec().GetSetup().GetCommands(); len(got) != 1 || got[0] != "go mod download" {
		t.Errorf("setup commands = %v, want [go mod download]", got)
	}

	// Second call should hit GetWorkspace and NOT call CreateWorkspace again.
	callsBefore := len(mock.calls)
	name2, err := ex.EnsureWorkspace(context.Background(), spec)
	if err != nil || name2 != wantName {
		t.Fatalf("EnsureWorkspace (get) = (%q, %v), want (%q, nil)", name2, err, wantName)
	}
	if len(mock.calls) != callsBefore+1 || mock.calls[callsBefore] != "GetWorkspace:"+wantName {
		t.Fatalf("unexpected calls on second EnsureWorkspace: %v", mock.calls[callsBefore:])
	}
}

func TestStart_OmitsProfileAndResumes(t *testing.T) {
	var created *v1alpha1.Task
	mock := &mockAXClient{
		createTaskFn: func(_ context.Context, req *v1alpha1.CreateTaskRequest) (*v1alpha1.Task, error) {
			created = req.GetTask()
			return created, nil
		},
		resumeTaskFn: func(_ context.Context, req *v1alpha1.ResumeTaskRequest) (*v1alpha1.Task, error) {
			return &v1alpha1.Task{Metadata: &v1alpha1.ObjectMeta{Name: req.GetName()}}, nil
		},
	}

	ex := NewWithClient(config.AXConfig{Atespace: "default"}, mock)
	id, err := ex.Start(context.Background(), runtime.RunRequest{
		TurnID:        "abc-123",
		SessionID:     "gke-labs-demo-issue-42",
		WorkspaceName: "ws-gke-labs-demo-20261217",
		GatewayName:   "gw-agent",
		CallbackURL:   "http://overseer-ax.svc:8090",
		TurnToken:     "tok-secret",
		Labels:        map[string]string{"custom": "val"},
		Debug:         true,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if id != "task-abc-123" {
		t.Fatalf("id = %q, want task-abc-123", id)
	}
	if len(mock.calls) != 2 || mock.calls[0] != "CreateTask:task-abc-123" || mock.calls[1] != "ResumeTask:task-abc-123" {
		t.Fatalf("call order = %v, want CreateTask then ResumeTask", mock.calls)
	}
	if created.GetSpec().GetProfile() != nil {
		t.Errorf("spec.profile must be nil so AX hits pre-warmed workspace snapshot, got %+v", created.GetSpec().GetProfile())
	}
	if created.GetSpec().GetWorkspace().GetName() != "ws-gke-labs-demo-20261217" {
		t.Errorf("workspace = %q", created.GetSpec().GetWorkspace().GetName())
	}
	if created.GetSpec().GetGateway().GetName() != "gw-agent" {
		t.Errorf("gateway = %q", created.GetSpec().GetGateway().GetName())
	}
	if created.GetSpec().GetSessionId() != "gke-labs-demo-issue-42" {
		t.Errorf("session_id = %q", created.GetSpec().GetSessionId())
	}
	if !created.GetSpec().GetDebug() {
		t.Errorf("debug = false, want true")
	}
	if cmds := created.GetSpec().GetCommands(); len(cmds) != 1 || cmds[0] != "overseer-wrap" {
		t.Errorf("commands = %v, want [overseer-wrap]", cmds)
	}
	if created.GetMetadata().GetLabels()[LabelTurnID] != "abc-123" {
		t.Errorf("turn-id label = %q, want abc-123", created.GetMetadata().GetLabels()[LabelTurnID])
	}
	envMap := map[string]string{}
	for _, ev := range created.GetSpec().GetEnv() {
		envMap[ev.GetName()] = ev.GetValue()
	}
	if envMap["OVERSEER_TURN_ID"] != "abc-123" ||
		envMap["OVERSEER_CALLBACK_URL"] != "http://overseer-ax.svc:8090" ||
		envMap["OVERSEER_TURN_TOKEN"] != "tok-secret" {
		t.Errorf("unexpected env: %v", envMap)
	}
}

func TestStatusMapping(t *testing.T) {
	cases := []struct {
		name  string
		state v1alpha1.TaskState
		err   error
		want  runtime.RunStatus
	}{
		{name: "not found", err: status.Error(codes.NotFound, "gone"), want: runtime.RunMissing},
		{name: "crashed", state: v1alpha1.TaskState_TASK_STATE_CRASHED, want: runtime.RunCrashed},
		{name: "running", state: v1alpha1.TaskState_TASK_STATE_RUNNING, want: runtime.RunRunning},
		{name: "suspended", state: v1alpha1.TaskState_TASK_STATE_SUSPENDED, want: runtime.RunPending},
		{name: "resuming", state: v1alpha1.TaskState_TASK_STATE_RESUMING, want: runtime.RunPending},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := &mockAXClient{
				getTaskFn: func(_ context.Context, _ *v1alpha1.GetTaskRequest) (*v1alpha1.Task, error) {
					if tc.err != nil {
						return nil, tc.err
					}
					return &v1alpha1.Task{Status: &v1alpha1.TaskStatus{State: tc.state}}, nil
				},
			}
			ex := NewWithClient(config.AXConfig{}, mock)
			got, err := ex.Status(context.Background(), "task-1")
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Status = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestListActive_Pagination(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	page2Calls := 0
	mock := &mockAXClient{
		listTasksFn: func(_ context.Context, req *v1alpha1.ListTasksRequest) (*v1alpha1.ListTasksResponse, error) {
			if req.GetPageSize() != 1000 {
				t.Errorf("page_size = %d, want 1000", req.GetPageSize())
			}
			switch req.GetPageToken() {
			case "":
				return &v1alpha1.ListTasksResponse{
					Tasks: []*v1alpha1.Task{
						{
							Metadata: &v1alpha1.ObjectMeta{
								Name: "task-1",
								Labels: map[string]string{
									LabelManagedBy: ManagedByValue,
									LabelTurnID:    "turn-1",
								},
								CreateTime: timestamppb.New(now),
							},
							Status: &v1alpha1.TaskStatus{State: v1alpha1.TaskState_TASK_STATE_RUNNING},
						},
						{
							Metadata: &v1alpha1.ObjectMeta{
								Name: "task-deleting",
								Labels: map[string]string{
									LabelManagedBy: ManagedByValue,
									LabelTurnID:    "turn-deleting",
								},
								DeleteTime: timestamppb.New(now),
							},
							Status: &v1alpha1.TaskStatus{State: v1alpha1.TaskState_TASK_STATE_DELETING},
						},
						{
							Metadata: &v1alpha1.ObjectMeta{
								Name:   "task-unmanaged",
								Labels: map[string]string{LabelTurnID: "turn-unmanaged"},
							},
							Status: &v1alpha1.TaskStatus{State: v1alpha1.TaskState_TASK_STATE_RUNNING},
						},
						{
							Metadata: &v1alpha1.ObjectMeta{
								Name: "task-other-manager",
								Labels: map[string]string{
									LabelManagedBy: "someone-else",
									LabelTurnID:    "turn-other",
								},
							},
							Status: &v1alpha1.TaskStatus{State: v1alpha1.TaskState_TASK_STATE_RUNNING},
						},
					},
					NextPageToken: "page-2",
				}, nil
			case "page-2":
				page2Calls++
				if page2Calls > 1 {
					t.Fatalf("ListTasks looped on repeated page token %q", req.GetPageToken())
				}
				return &v1alpha1.ListTasksResponse{
					Tasks: []*v1alpha1.Task{
						{
							Metadata: &v1alpha1.ObjectMeta{Name: "task-unlabeled"},
							Status:   &v1alpha1.TaskStatus{State: v1alpha1.TaskState_TASK_STATE_SUSPENDED},
						},
						{
							Metadata: &v1alpha1.ObjectMeta{
								Name:   "task-missing-turn-id",
								Labels: map[string]string{LabelManagedBy: ManagedByValue},
							},
							Status: &v1alpha1.TaskStatus{State: v1alpha1.TaskState_TASK_STATE_RUNNING},
						},
						{
							Metadata: &v1alpha1.ObjectMeta{
								Name: "task-2",
								Labels: map[string]string{
									LabelManagedBy: ManagedByValue,
									LabelTurnID:    "turn-2",
								},
							},
							Status: &v1alpha1.TaskStatus{State: v1alpha1.TaskState_TASK_STATE_SUSPENDED},
						},
					},
					// Repeat the same page token to verify termination guard.
					NextPageToken: "page-2",
				}, nil
			default:
				t.Fatalf("unexpected page token %q", req.GetPageToken())
				return nil, nil
			}
		},
	}

	ex := NewWithClient(config.AXConfig{}, mock)
	runs, err := ex.ListActive(context.Background())
	if err != nil {
		t.Fatalf("ListActive: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("len(runs) = %d, want 2: %+v", len(runs), runs)
	}
	if runs[0].TurnID != "turn-1" || !runs[0].CreatedAt.Equal(now) {
		t.Errorf("runs[0] = %+v", runs[0])
	}
	if runs[1].TurnID != "turn-2" {
		t.Errorf("runs[1].TurnID = %q, want turn-2", runs[1].TurnID)
	}
}

func TestDelete_IgnoresNotFound(t *testing.T) {
	mock := &mockAXClient{
		deleteTaskFn: func(_ context.Context, _ *v1alpha1.DeleteTaskRequest) (*emptypb.Empty, error) {
			return nil, status.Error(codes.NotFound, "already deleted")
		},
	}
	ex := NewWithClient(config.AXConfig{}, mock)
	if err := ex.Delete(context.Background(), "task-gone"); err != nil {
		t.Fatalf("Delete(NotFound) = %v, want nil", err)
	}
}

func TestDNSNameTruncation(t *testing.T) {
	longID := strings.Repeat("a", 100) + "-1"
	longID2 := strings.Repeat("a", 100) + "-2"
	n1, n2 := TaskName(longID), TaskName(longID2)
	if len(n1) > 63 || len(n2) > 63 {
		t.Fatalf("task names too long: %d, %d", len(n1), len(n2))
	}
	if n1 == n2 {
		t.Fatalf("expected distinct truncated task names, both %q", n1)
	}

	ex := NewWithClient(config.AXConfig{WorkspaceRotateAt: "20261217"}, nil)
	ws := ex.WorkspaceName(runtime.WorkspaceSpec{
		Repo: domain.RepoRef{
			Owner: strings.Repeat("o", 40),
			Name:  strings.Repeat("r", 40),
		},
		Image: "ghcr.io/example/runner@sha256:deadbeef",
	})
	if len(ws) > 63 {
		t.Fatalf("workspace name too long: %d (%q)", len(ws), ws)
	}
	if !strings.HasSuffix(ws, "-20261217") {
		t.Fatalf("workspace name %q missing date suffix", ws)
	}
}

func TestWorkspaceName_ChangesWithSpec(t *testing.T) {
	ex := NewWithClient(config.AXConfig{WorkspaceRotateAt: "20261217"}, nil)
	base := runtime.WorkspaceSpec{
		Repo:          domain.RepoRef{Owner: "gke-labs", Name: "demo"},
		CloneURL:      "https://github.com/gke-labs/demo.git",
		DefaultBranch: "main",
		Image:         "ghcr.io/example/runner@sha256:aaaa",
		SetupCommands: []string{"go mod download"},
		SetupGateway:  "gw-setup",
	}
	baseName := ex.WorkspaceName(base)

	// Empty DefaultBranch normalizes to "main" when CloneURL is set.
	emptyBranch := base
	emptyBranch.DefaultBranch = ""
	if got := ex.WorkspaceName(emptyBranch); got != baseName {
		t.Errorf("empty DefaultBranch = %q, want %q", got, baseName)
	}

	variants := []struct {
		label string
		mut   func(*runtime.WorkspaceSpec)
	}{
		{"image", func(s *runtime.WorkspaceSpec) { s.Image = "ghcr.io/example/runner@sha256:bbbb" }},
		{"clone_url", func(s *runtime.WorkspaceSpec) { s.CloneURL = "https://github.com/gke-labs/other.git" }},
		{"default_branch", func(s *runtime.WorkspaceSpec) { s.DefaultBranch = "master" }},
		{"setup_gateway", func(s *runtime.WorkspaceSpec) { s.SetupGateway = "gw-setup-2" }},
		{"setup_commands", func(s *runtime.WorkspaceSpec) { s.SetupCommands = []string{"go mod download", "npm ci"} }},
		{"setup_command_boundary", func(s *runtime.WorkspaceSpec) { s.SetupCommands = []string{"go mod", "download"} }},
	}
	seen := map[string]string{baseName: "base"}
	for _, tc := range variants {
		v := base
		tc.mut(&v)
		got := ex.WorkspaceName(v)
		if prev, dup := seen[got]; dup {
			t.Errorf("variant %s collided with %s: %q", tc.label, prev, got)
		}
		seen[got] = tc.label
	}

	// Oversized WorkspaceRotateAt still stays <= 63 chars and distinguishes images.
	exLong := NewWithClient(config.AXConfig{WorkspaceRotateAt: strings.Repeat("9", 60)}, nil)
	alt := base
	alt.Image = "ghcr.io/example/runner@sha256:bbbb"
	l1, l2 := exLong.WorkspaceName(base), exLong.WorkspaceName(alt)
	if len(l1) > 63 || len(l2) > 63 {
		t.Fatalf("oversized rotate suffix names too long: %d, %d", len(l1), len(l2))
	}
	if l1 == l2 {
		t.Fatalf("oversized rotate suffix names collided: %q", l1)
	}
}

func TestTruncateDNSWithHash_EdgeLengths(t *testing.T) {
	for _, maxLen := range []int{0, 4, 7, 8, 9, 10, 12} {
		got := truncateDNSWithHash("some-very-long-identifier", maxLen)
		if len(got) > maxLen {
			t.Errorf("maxLen=%d: len(%q)=%d exceeds limit", maxLen, got, len(got))
		}
		if strings.HasSuffix(got, "-") || strings.HasPrefix(got, "-") {
			t.Errorf("maxLen=%d: %q has leading/trailing dash", maxLen, got)
		}
	}
}

func TestNew_RejectsHTTPS(t *testing.T) {
	for _, addr := range []string{"https://ax-server:8443", "HTTPS://ax-server:8443"} {
		if _, err := New(config.AXConfig{ServerAddr: addr}); err == nil {
			t.Errorf("New(%q) succeeded, want error rejecting https://", addr)
		}
	}
}

func TestStart_ResumeFailureDeletesTask(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var deletedName string
	var delCtxErr error
	var delHasDeadline bool

	mock := &mockAXClient{
		createTaskFn: func(_ context.Context, req *v1alpha1.CreateTaskRequest) (*v1alpha1.Task, error) {
			return req.GetTask(), nil
		},
		resumeTaskFn: func(_ context.Context, _ *v1alpha1.ResumeTaskRequest) (*v1alpha1.Task, error) {
			cancel()
			return nil, errors.New("resume boom")
		},
		deleteTaskFn: func(dctx context.Context, req *v1alpha1.DeleteTaskRequest) (*emptypb.Empty, error) {
			deletedName = req.GetName()
			delCtxErr = dctx.Err()
			_, delHasDeadline = dctx.Deadline()
			return &emptypb.Empty{}, nil
		},
	}

	ex := NewWithClient(config.AXConfig{Atespace: "default"}, mock)
	if _, err := ex.Start(ctx, runtime.RunRequest{TurnID: "t-resume-fail"}); err == nil {
		t.Fatal("Start succeeded, want error")
	}
	if deletedName != "task-t-resume-fail" {
		t.Fatalf("deletedName = %q, want task-t-resume-fail", deletedName)
	}
	if delCtxErr != nil {
		t.Fatalf("delete context was canceled: %v", delCtxErr)
	}
	if !delHasDeadline {
		t.Fatal("expected delete context to have a deadline")
	}
}

func TestEnsureWorkspace_PreparingFallsThrough(t *testing.T) {
	createCalled := false
	mock := &mockAXClient{
		getWorkspaceFn: func(_ context.Context, req *v1alpha1.GetWorkspaceRequest) (*v1alpha1.Workspace, error) {
			return &v1alpha1.Workspace{
				Metadata: &v1alpha1.ObjectMeta{Name: req.GetName()},
				Status:   &v1alpha1.WorkspaceStatus{Phase: v1alpha1.WorkspacePhasePreparing},
			}, nil
		},
		createWorkspaceFn: func(_ context.Context, req *v1alpha1.CreateWorkspaceRequest) (*v1alpha1.Workspace, error) {
			createCalled = true
			return req.GetWorkspace(), nil
		},
	}

	ex := NewWithClient(config.AXConfig{Atespace: "default", WorkspaceRotateAt: "20261217"}, mock)
	if _, err := ex.EnsureWorkspace(context.Background(), runtime.WorkspaceSpec{
		Repo: domain.RepoRef{Owner: "org", Name: "repo"},
	}); err != nil {
		t.Fatalf("EnsureWorkspace: %v", err)
	}
	if !createCalled {
		t.Fatal("expected CreateWorkspace to be called when existing workspace is Preparing")
	}
}
