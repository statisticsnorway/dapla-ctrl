package metamapper

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	privilegedaccessmanager "cloud.google.com/go/privilegedaccessmanager/apiv1"
	"cloud.google.com/go/privilegedaccessmanager/apiv1/privilegedaccessmanagerpb"
	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"
	"cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/api/option"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakePAMServer struct {
	privilegedaccessmanagerpb.UnimplementedPrivilegedAccessManagerServer
	entitlement    *privilegedaccessmanagerpb.Entitlement
	getRequests    []*privilegedaccessmanagerpb.GetEntitlementRequest
	createRequests []*privilegedaccessmanagerpb.CreateEntitlementRequest
	updateRequests []*privilegedaccessmanagerpb.UpdateEntitlementRequest
	getErr         error
	createErr      error
	updateErr      error
	operationErr   *rpcstatus.Status
}

func (s *fakePAMServer) GetEntitlement(_ context.Context, req *privilegedaccessmanagerpb.GetEntitlementRequest) (*privilegedaccessmanagerpb.Entitlement, error) {
	s.getRequests = append(s.getRequests, req)
	if s.getErr != nil {
		return nil, s.getErr
	}
	if s.entitlement == nil {
		return nil, status.Error(codes.NotFound, "not found")
	}
	if req.Name != s.entitlement.Name {
		return nil, status.Error(codes.InvalidArgument, "unexpected entitlement name")
	}
	return proto.Clone(s.entitlement).(*privilegedaccessmanagerpb.Entitlement), nil
}

func (s *fakePAMServer) CreateEntitlement(_ context.Context, req *privilegedaccessmanagerpb.CreateEntitlementRequest) (*longrunningpb.Operation, error) {
	s.createRequests = append(s.createRequests, req)
	if s.createErr != nil {
		return nil, s.createErr
	}
	s.entitlement = proto.Clone(req.Entitlement).(*privilegedaccessmanagerpb.Entitlement)
	s.entitlement.Etag = "current-version"
	s.entitlement.CreateTime = timestamppb.Now()
	s.entitlement.State = privilegedaccessmanagerpb.Entitlement_AVAILABLE
	return s.operation()
}

func (s *fakePAMServer) UpdateEntitlement(_ context.Context, req *privilegedaccessmanagerpb.UpdateEntitlementRequest) (*longrunningpb.Operation, error) {
	s.updateRequests = append(s.updateRequests, req)
	if s.updateErr != nil {
		return nil, s.updateErr
	}
	if req.Entitlement.Etag != s.entitlement.Etag {
		return nil, status.Error(codes.Aborted, "etag mismatch")
	}
	s.entitlement = proto.Clone(req.Entitlement).(*privilegedaccessmanagerpb.Entitlement)
	return s.operation()
}

func (s *fakePAMServer) operation() (*longrunningpb.Operation, error) {
	op := &longrunningpb.Operation{Name: "folders/123/locations/global/operations/test", Done: true}
	if s.operationErr != nil {
		op.Result = &longrunningpb.Operation_Error{Error: s.operationErr}
		return op, nil
	}
	response, err := anypb.New(s.entitlement)
	if err != nil {
		return nil, err
	}
	op.Result = &longrunningpb.Operation_Response{Response: response}
	return op, nil
}

func newFakePAMClient(t *testing.T, server *fakePAMServer) *GooglePrivilegedAccessManager {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	grpcServer := grpc.NewServer()
	privilegedaccessmanagerpb.RegisterPrivilegedAccessManagerServer(grpcServer, server)
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client, err := privilegedaccessmanager.NewClient(t.Context(), option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return &GooglePrivilegedAccessManager{client: client}
}

func TestEnsureEntitlement_CreatesAndReconcilesPolicy(t *testing.T) {
	server := &fakePAMServer{}
	client := newFakePAMClient(t, server)
	principals := []string{"serviceAccount:reader@test.iam.gserviceaccount.com", "user:reader@example.com", "group:readers@example.com"}
	role := "roles/storage.objectViewer"
	condition := `resource.name.startsWith("projects/_/buckets/ssb-my-team-data-produkt-dev/")`
	if err := client.EnsureEntitlement(t.Context(), "123", "custom-reader", role, condition, principals, time.Hour); err != nil {
		t.Fatal(err)
	}
	if len(server.createRequests) != 1 {
		t.Fatalf("got %d creates, want 1", len(server.createRequests))
	}
	request := server.createRequests[0]
	if request.Parent != "folders/123/locations/global" || request.EntitlementId != "custom-reader" {
		t.Fatalf("incorrect folder scope: %v", request)
	}
	entitlement := request.Entitlement
	access := entitlement.PrivilegedAccess.GetGcpIamAccess()
	if entitlement.Name != "folders/123/locations/global/entitlements/custom-reader" ||
		access.Resource != "//cloudresourcemanager.googleapis.com/folders/123" ||
		access.ResourceType != "cloudresourcemanager.googleapis.com/Folder" {
		t.Fatalf("incorrect entitlement scope: %v", entitlement)
	}
	if len(access.RoleBindings) != 1 || access.RoleBindings[0].Role != role ||
		access.RoleBindings[0].ConditionExpression != condition {
		t.Fatalf("incorrect roles or unexpected condition: %v", access.RoleBindings)
	}
	if len(entitlement.EligibleUsers) != 1 {
		t.Fatalf("incorrect eligible principals: %v", entitlement.EligibleUsers)
	}
	if diff := cmp.Diff(principals, entitlement.EligibleUsers[0].Principals); diff != "" {
		t.Fatalf("incorrect eligible principals (-want +got):\n%s", diff)
	}
	if entitlement.ApprovalWorkflow != nil || entitlement.RequesterJustificationConfig.GetNotMandatory() == nil ||
		entitlement.MaxRequestDuration.AsDuration() != time.Hour {
		t.Fatalf("incorrect grant policy: %v", entitlement)
	}

	if err := client.EnsureEntitlement(t.Context(), "123", "custom-reader", role, condition, principals, time.Hour); err != nil {
		t.Fatal(err)
	}
	if len(server.createRequests) != 1 || len(server.updateRequests) != 0 {
		t.Fatal("unchanged entitlement must not be created or updated again")
	}

	server.entitlement.PrivilegedAccess.GetGcpIamAccess().RoleBindings[0].Role = "roles/storage.admin"
	server.entitlement.ApprovalWorkflow = &privilegedaccessmanagerpb.ApprovalWorkflow{
		ApprovalWorkflow: &privilegedaccessmanagerpb.ApprovalWorkflow_ManualApprovals{
			ManualApprovals: &privilegedaccessmanagerpb.ManualApprovals{},
		},
	}
	newPrincipals := []string{"group:other-readers@example.com"}
	newRole := "organizations/573742569423/roles/ssb.bucket.read"
	newCondition := `resource.name.startsWith("projects/_/buckets/ssb-my-team-data-produkt-prod/")`
	if err := client.EnsureEntitlement(t.Context(), "123", "custom-reader", newRole, newCondition, newPrincipals, 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	if len(server.updateRequests) != 1 {
		t.Fatalf("got %d updates, want 1", len(server.updateRequests))
	}
	update := server.updateRequests[0]
	if update.Entitlement.Etag != "current-version" {
		t.Fatal("update must use existing etag")
	}
	expected := proto.Clone(entitlement).(*privilegedaccessmanagerpb.Entitlement)
	expected.Etag = "current-version"
	expected.EligibleUsers[0].Principals = newPrincipals
	expected.PrivilegedAccess.GetGcpIamAccess().RoleBindings[0].Role = newRole
	expected.PrivilegedAccess.GetGcpIamAccess().RoleBindings[0].ConditionExpression = newCondition
	expected.MaxRequestDuration = durationpb.New(2 * time.Hour)
	if diff := cmp.Diff(expected, update.Entitlement, protocmp.Transform()); diff != "" {
		t.Fatalf("update policy mismatch (-want +got):\n%s", diff)
	}
	wantPaths := []string{"eligible_users", "privileged_access", "max_request_duration", "approval_workflow", "requester_justification_config"}
	if diff := cmp.Diff(wantPaths, update.UpdateMask.Paths); diff != "" {
		t.Fatalf("update mask mismatch (-want +got):\n%s", diff)
	}
}

func TestEnsureEntitlement_UpdatesOnlyCondition(t *testing.T) {
	server := &fakePAMServer{}
	client := newFakePAMClient(t, server)
	principals := []string{"user:reader@example.com"}
	for _, condition := range []string{"false", `resource.type == "storage.googleapis.com/Object"`, `resource.type == "storage.googleapis.com/Object"`} {
		if err := client.EnsureEntitlement(t.Context(), "123", "custom-reader", "roles/storage.objectViewer", condition, principals, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if len(server.createRequests) != 1 || len(server.updateRequests) != 1 {
		t.Fatalf("expected one create and one condition-only update, got %d creates and %d updates", len(server.createRequests), len(server.updateRequests))
	}
	if server.entitlement.PrivilegedAccess.GetGcpIamAccess().RoleBindings[0].ConditionExpression != `resource.type == "storage.googleapis.com/Object"` {
		t.Fatalf("condition was not updated: %v", server.entitlement)
	}
}

func TestEnsureEntitlement_RejectsEmptyCondition(t *testing.T) {
	server := &fakePAMServer{}
	client := newFakePAMClient(t, server)
	err := client.EnsureEntitlement(t.Context(), "123", "custom-reader", "roles/storage.objectViewer", "  ", []string{"user:reader@example.com"}, time.Hour)
	if err == nil || !strings.Contains(err.Error(), "PAM IAM condition is required") {
		t.Fatalf("got %v, want missing condition error", err)
	}
	if len(server.createRequests) != 0 {
		t.Fatal("an unconditional entitlement must not be created")
	}
}

func TestEnsureEntitlement_ValidatesID(t *testing.T) {
	for _, tt := range []struct {
		id    string
		valid bool
	}{
		{id: ""},
		{id: "abc"},
		{id: "abcd", valid: true},
		{id: strings.Repeat("a", 63), valid: true},
		{id: strings.Repeat("a", 64)},
		{id: "1-reader"},
		{id: "Uppercase"},
		{id: "read_only"},
		{id: "reader/other"},
		{id: " reader "},
		{id: "reader-123", valid: true},
	} {
		t.Run(tt.id, func(t *testing.T) {
			server := &fakePAMServer{}
			client := newFakePAMClient(t, server)
			err := client.EnsureEntitlement(t.Context(), "123", tt.id, "roles/storage.objectViewer", "false", []string{"user:reader@example.com"}, time.Hour)
			if tt.valid {
				if err != nil {
					t.Fatal(err)
				}
				if len(server.createRequests) != 1 || server.createRequests[0].EntitlementId != tt.id {
					t.Fatalf("configured ID was not used: %v", server.createRequests)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), "PAM entitlement ID must be") {
					t.Fatalf("expected invalid ID error, got %v", err)
				}
				if len(server.getRequests) != 0 || len(server.createRequests) != 0 || len(server.updateRequests) != 0 {
					t.Fatal("invalid ID must not call PAM")
				}
			}
		})
	}
}

func TestEnsureEntitlement_PropagatesFailures(t *testing.T) {
	tests := map[string]struct {
		getErr       error
		createErr    error
		updateErr    error
		operationErr *rpcstatus.Status
		existing     bool
		want         string
	}{
		"get":              {getErr: status.Error(codes.PermissionDenied, "denied"), want: "get entitlement"},
		"create":           {createErr: status.Error(codes.PermissionDenied, "denied"), want: "create entitlement"},
		"create operation": {operationErr: &rpcstatus.Status{Code: int32(codes.Internal), Message: "failed"}, want: "wait for entitlement creation"},
		"update":           {existing: true, updateErr: status.Error(codes.Aborted, "conflict"), want: "update entitlement"},
		"update operation": {existing: true, operationErr: &rpcstatus.Status{Code: int32(codes.Internal), Message: "failed"}, want: "wait for entitlement update"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			server := &fakePAMServer{getErr: tt.getErr, createErr: tt.createErr, updateErr: tt.updateErr, operationErr: tt.operationErr}
			if tt.existing {
				server.entitlement = &privilegedaccessmanagerpb.Entitlement{
					Name: "folders/123/locations/global/entitlements/ssb-bucket-read",
					Etag: "current-version",
				}
			}
			client := newFakePAMClient(t, server)
			err := client.EnsureEntitlement(t.Context(), "123", "ssb-bucket-read", "roles/storage.objectViewer", "false", []string{"user:reader@example.com"}, time.Hour)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want error containing %q", err, tt.want)
			}
		})
	}
}

type fakeFoldersServer struct {
	resourcemanagerpb.UnimplementedFoldersServer
	policy      *iampb.Policy
	setRequests []*iampb.SetIamPolicyRequest
}

func (s *fakeFoldersServer) GetIamPolicy(context.Context, *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	return proto.Clone(s.policy).(*iampb.Policy), nil
}

func (s *fakeFoldersServer) SetIamPolicy(_ context.Context, req *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	s.setRequests = append(s.setRequests, req)
	s.policy = req.Policy
	return s.policy, nil
}

func TestEnsurePermissions_NoRoles(t *testing.T) {
	client := &GooglePrivilegedAccessManager{}
	if err := client.EnsurePermissions(t.Context(), "123", []string{"user:reader@example.com"}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestEnsurePermissions_GrantsConfiguredRolesIdempotently(t *testing.T) {
	server := &fakeFoldersServer{policy: &iampb.Policy{}}
	listener := bufconn.Listen(1024 * 1024)
	grpcServer := grpc.NewServer()
	resourcemanagerpb.RegisterFoldersServer(grpcServer, server)
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	folders, err := resourcemanager.NewFoldersClient(t.Context(), option.WithGRPCConn(conn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = folders.Close() })
	client := &GooglePrivilegedAccessManager{folders: folders}

	principals := []string{"user:reader@example.com", "group:readers@example.com"}
	roles := []string{"roles/privilegedaccessmanager.viewer", "roles/browser"}
	for range 2 {
		if err := client.EnsurePermissions(t.Context(), "123", principals, roles); err != nil {
			t.Fatal(err)
		}
	}
	if len(server.setRequests) != 1 || server.setRequests[0].Resource != "folders/123" {
		t.Fatalf("expected one SetIamPolicy on folders/123, got %+v", server.setRequests)
	}
	want := &iampb.Policy{Bindings: []*iampb.Binding{
		{Role: roles[0], Members: principals},
		{Role: roles[1], Members: principals},
	}}
	if diff := cmp.Diff(want, server.policy, protocmp.Transform()); diff != "" {
		t.Fatalf("unexpected policy (-want +got):\n%s", diff)
	}
}
