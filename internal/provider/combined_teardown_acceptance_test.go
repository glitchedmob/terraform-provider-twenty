// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glitchedmob/terraform-provider-twenty/internal/acceptance"
	"github.com/glitchedmob/terraform-provider-twenty/internal/client"
	"github.com/google/uuid"
	"github.com/oapi-codegen/nullable"
)

// The minimum supported server must remove an accepted member and its role in
// one destroy, without cache maintenance, reassignment, or retries. A local
// binary/dev override lets us count mutations and check final state explicitly.
func testAccCombinedTeardown(t *testing.T, fixture *acceptance.Fixture, engine string) {
	admins := protectedAdminIdentities(t, fixture)
	endpoint, err := url.Parse(fixture.Stack.Endpoint)
	if err != nil {
		t.Fatal("parse disposable endpoint")
	}
	proxy := httputil.NewSingleHostReverseProxy(endpoint)
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	proxy.Transport = transport
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		http.Error(w, "disposable Metadata forwarding failed", http.StatusBadGateway)
	}
	var lock sync.Mutex
	calls := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/metadata" {
			http.Error(w, "Metadata only", http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var request struct {
			Operation string `json:"operationName"`
		}
		if json.Unmarshal(body, &request) != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		lock.Lock()
		calls[request.Operation]++
		lock.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		proxy.ServeHTTP(w, r)
	}))
	defer server.Close()
	count := func(op string) int { lock.Lock(); defer lock.Unlock(); return calls[op] }
	cli := newDisposableCLI(t, fixture, server.URL, engine)
	email := "combined-teardown-" + uuid.NewString() + "@acceptance.example"
	cli.writeConfig(t, fmt.Sprintf(`terraform {
 required_providers { twenty = { source = "registry.terraform.io/glitchedmob/twenty" } }
}
provider "twenty" { allow_insecure_http = true }
resource "twenty_role" "custom" {
 label = "Combined %s teardown regression"
 permission_flags = []
}
resource "twenty_workspace_member" "declared" {
 email = %q
 role_id = twenty_role.custom.id
}
`, engine, email))
	cli.requireSuccess(t, "apply", "-auto-approve")
	before := cli.resources(t)
	roleID, validID := before["twenty_role.custom"]["id"].(string)
	if !validID || !validRoleUUID(roleID) {
		t.Fatal("Terraform did not record a native custom-role ID")
	}
	compoundID := memberImportID(fixture.WorkspaceID, email)
	if len(before) != 2 || before["twenty_workspace_member.declared"]["status"] != "pending" || before["twenty_workspace_member.declared"]["id"] != compoundID {
		t.Fatal("Terraform did not own both the custom role and pending membership")
	}
	cli.requireSuccess(t, "plan", "-detailed-exitcode")
	cli.requireSuccess(t, "state", "rm", "twenty_workspace_member.declared")
	cli.requireSuccess(t, "import", "twenty_workspace_member.declared", compoundID)
	cli.requireSuccess(t, "plan", "-detailed-exitcode")
	_, err = client.UpdateOneRole(t.Context(), fixture.Operator.API, client.UpdateRoleInput{
		Id: roleID, Update: client.UpdateRolePayload{CanAccessAllInboxChannels: nullable.NewNullableWithValue(true)},
	})
	if err != nil {
		t.Fatal("introduce out-of-band role grant")
	}
	if _, code := cli.run(t, "plan", "-detailed-exitcode"); code != 2 {
		t.Fatal("expected a plan to remove the out-of-band grant")
	}
	cli.requireSuccess(t, "apply", "-auto-approve")
	cli.requireSuccess(t, "plan", "-detailed-exitcode")
	account := fixture.AcceptInvitation(t, email, roleID)
	cli.requireSuccess(t, "apply", "-refresh-only", "-auto-approve")
	cli.requireSuccess(t, "plan", "-detailed-exitcode")
	accepted := cli.resources(t)["twenty_workspace_member.declared"]
	if accepted["status"] != "accepted" || accepted["member_id"] != account.MemberID || accepted["id"] != compoundID || accepted["ownership_confirmed"] != true || accepted["invitation_id"] != nil {
		t.Fatal("accepted access did not preserve its compound identity/ownership")
	}
	cli.requireSuccess(t, "destroy", "-auto-approve")
	if count("DeleteOneRole") != 1 || count("DeleteUserFromWorkspace") != 1 || count("SendInvitations") != 1 || count("UpdateWorkspaceMemberRole") != 0 || count("DeleteWorkspaceInvitation") != 0 || count("CreateOneRole") != 1 || count("UpsertPermissionFlags") != 2 || count("UpdateOneRole") != 1 {
		t.Fatal("combined teardown retried or attempted an unrelated assignment/cache repair")
	}
	if len(cli.resources(t)) != 0 {
		t.Fatal("one destroy must remove both the member and custom role from Terraform state")
	}
	session, err := client.NewSession(t.Context(), fixture.Stack.Endpoint, fixture.Operator.Email, fixture.Operator.Password, true)
	if err != nil {
		t.Fatal("authenticate fresh operator after combined destroy")
	}
	snapshot, err := readMemberSnapshot(t.Context(), session.Client(), session.Identity())
	if err != nil {
		t.Fatal("read fresh server state after combined destroy")
	}
	access, err := snapshot.access(email)
	if err != nil || access.status != "absent" || snapshot.role(roleID) != nil {
		t.Fatal("one destroy must remove the custom role, accepted member, and invitation from the server")
	}
	if !reflect.DeepEqual(protectedAdminIdentities(t, fixture), admins) {
		t.Fatal("combined teardown changed protected administrator identities or permissions")
	}
	t.Log("verified minimum-version combined teardown: one destroy removed both resources from state/server, one deletion request each, no maintenance or retry, both administrators preserved")
}

func protectedAdminIdentities(t *testing.T, fixture *acceptance.Fixture) []client.Identity {
	t.Helper()
	var admins []client.Identity
	for _, admin := range []*acceptance.Account{fixture.Operator, fixture.Recovery} {
		fresh, err := client.NewSession(t.Context(), fixture.Stack.Endpoint, admin.Email, admin.Password, true)
		if err != nil || fresh.Identity().WorkspaceMemberID != admin.MemberID || fresh.Identity().UserID != admin.UserID {
			t.Fatal("protected administrator identity or login changed")
		}
		identity, err := client.CurrentUser(t.Context(), fresh.Client())
		if err != nil {
			t.Fatal("read protected administrator assignment")
		}
		member, err := identity.CurrentUser.WorkspaceMember.Get()
		if err != nil || len(member.Roles) != 1 || member.Roles[0].Id != fixture.AdminRole.Id || member.UserId != admin.UserID || fresh.Identity().WorkspaceID != fixture.WorkspaceID {
			t.Fatal("protected administrator role or workspace changed")
		}
		roles, err := fresh.GetRoles(t.Context())
		if err != nil {
			t.Fatal("read protected administrator role properties")
		}
		found := false
		for _, role := range roles.GetRoles {
			if role.Id == fixture.AdminRole.Id {
				found = reflect.DeepEqual(role.RoleProperties, fixture.AdminRole)
			}
		}
		if !found {
			t.Fatal("unmanaged administrator role properties changed")
		}
		admins = append(admins, fresh.Identity())
	}
	return admins
}

type disposableCLI struct {
	dir    string
	binary string
	env    []string
}

func newDisposableCLI(t *testing.T, fixture *acceptance.Fixture, endpoint, engine string) *disposableCLI {
	t.Helper()
	// go-plugin creates its Unix socket in TMPDIR. Full subtest names can
	// exceed the socket path limit on macOS.
	dir, err := os.MkdirTemp("", "twenty-")
	if err != nil {
		t.Fatal("create disposable CLI directory")
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error("remove disposable CLI directory")
		}
	})
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal("create local provider binary directory")
	}
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate local provider source")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	// Plugin Testing can put HOME in the parent test's temporary directory.
	// Keep any resulting module cache writable so TempDir cleanup can remove it.
	build := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-modcacherw", "-o", filepath.Join(bin, "terraform-provider-twenty"), ".")
	build.Dir = filepath.Join(filepath.Dir(source), "../..")
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(key, "TWENTY_") && !strings.HasPrefix(key, "TF_") {
			build.Env = append(build.Env, entry)
		}
	}
	if _, err := build.CombinedOutput(); err != nil {
		t.Fatal("build local acceptance provider binary")
	}
	config := filepath.Join(dir, "terraform.rc")
	if err := os.WriteFile(config, []byte(fmt.Sprintf("provider_installation {\n dev_overrides {\n \"registry.terraform.io/glitchedmob/twenty\" = %q\n }\n direct {}\n}\n", bin)), 0o600); err != nil {
		t.Fatal("write local dev override")
	}
	binary, wantVersion := os.Getenv("TF_ACC_TERRAFORM_PATH"), "1.14.7"
	if engine == "tofu" {
		binary, wantVersion = os.Getenv("TF_ACC_TOFU_PATH"), "1.13.9"
	}
	if binary == "" {
		binary, err = exec.LookPath(engine)
		if err != nil {
			t.Fatalf("locate pinned %s executable", engine)
		}
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		t.Fatalf("resolve pinned %s executable", engine)
	}
	cli := &disposableCLI{dir: dir, binary: binary, env: []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir,
		"TF_CLI_CONFIG_FILE=" + config, "TF_CLI_ARGS=-no-color", "TF_IN_AUTOMATION=1", "TF_INPUT=0", "CHECKPOINT_DISABLE=1",
		"TWENTY_ENDPOINT=" + endpoint, "TWENTY_EMAIL=" + fixture.Operator.Email, "TWENTY_PASSWORD=" + fixture.Operator.Password,
	}}
	output, code := cli.run(t, "version", "-json")
	var version struct {
		TerraformVersion string `json:"terraform_version"`
	}
	if code != 0 || json.Unmarshal([]byte(output), &version) != nil || version.TerraformVersion != wantVersion {
		t.Fatalf("combined regression requires the pinned local %s %s binary", engine, wantVersion)
	}
	return cli
}

func (c *disposableCLI) writeConfig(t *testing.T, config string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, "main.tf"), []byte(config), 0o600); err != nil {
		t.Fatal("write disposable CLI configuration")
	}
}

func (c *disposableCLI) run(t *testing.T, args ...string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.binary, args...)
	cmd.Dir, cmd.Env = c.dir, c.env
	output, err := cmd.CombinedOutput()
	if err == nil {
		return string(output), 0
	}
	if ctx.Err() != nil {
		t.Fatal("disposable CLI command exceeded its timeout")
	}
	if exit, ok := err.(*exec.ExitError); ok {
		return string(output), exit.ExitCode()
	}
	t.Fatal("execute pinned local CLI binary")
	return "", -1
}

func (c *disposableCLI) requireSuccess(t *testing.T, args ...string) {
	t.Helper()
	if _, code := c.run(t, args...); code != 0 {
		// Never print CLI output. It can contain state or private runtime data.
		t.Fatalf("disposable CLI %s failed", args[0])
	}
}

func (c *disposableCLI) resources(t *testing.T) map[string]map[string]any {
	t.Helper()
	output, code := c.run(t, "show", "-json")
	var state struct {
		Values struct {
			RootModule struct {
				Resources []struct {
					Address string
					Values  map[string]any
				}
			} `json:"root_module"`
		}
	}
	if code != 0 || json.Unmarshal([]byte(output), &state) != nil {
		t.Fatal("read disposable CLI state in memory")
	}
	result := map[string]map[string]any{}
	for _, resource := range state.Values.RootModule.Resources {
		result[resource.Address] = resource.Values
	}
	return result
}
