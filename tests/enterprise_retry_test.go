package tests

import (
	goldap "github.com/go-ldap/ldap/v3"
	"github.com/locke-inc/directory-connector/internal/state"
	"strings"
	"testing"
)

func enterpriseRestartState(t *testing.T, r *enterpriseRig) {
	t.Helper()
	if err := r.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := state.Open(r.storePath)
	if err != nil {
		t.Fatal(err)
	}
	r.store = reopened
	t.Cleanup(func() { reopened.Close() })
}
func TestEnterpriseRetryCreateAfterRestart(t *testing.T) {
	r := enterpriseSetup(t)
	r.setUsers(enterprisePerson("alice", "1", false))
	r.run(t, false, false)
	r.setUsers(enterprisePerson("bob", "2", false))
	r.status = 403
	if out := r.run(t, false, true); out.Errors == 0 {
		t.Fatal("expected failed create")
	}
	info, _ := r.store.GetSyncInfo()
	if info.LastError == "" {
		t.Fatal("failure status was cleared")
	}
	enterpriseRestartState(t, r)
	r.status = 200
	r.resetCalls()
	if out := r.run(t, false, true); out.Created != 1 || out.Errors != 0 {
		t.Fatalf("retry did not converge: %+v", out)
	}
	r.requireCall(t, "POST", "/scim/v2/Users")
	mark, _ := r.store.GetHighWaterMark()
	if mark != 2 {
		t.Fatalf("successful retry cursor=%d", mark)
	}
	info, _ = r.store.GetSyncInfo()
	if info.LastError != "" {
		t.Fatal("successful retry did not clear failure")
	}
	r.resetCalls()
	r.run(t, false, true)
	if len(r.calls) != 0 {
		t.Fatal("completed change repeated")
	}
}
func TestEnterpriseRetryRevokeAfterRestartWithoutADChanges(t *testing.T) {
	r := enterpriseSetup(t)
	r.setUsers(enterprisePerson("alice", "1", false, "CN=Finance,DC=test"))
	r.run(t, false, false)
	if err := r.store.UpsertGroup(&state.SyncedGroup{ObjectGUID: "g", CN: "Finance", SCIMGroupID: "group-test", Members: `["alice"]`}); err != nil {
		t.Fatal(err)
	}
	// Profile/memberOf state already advanced, while a group operation has not.
	r.setUsers(enterprisePerson("alice", "2", false))
	r.status = 403
	out := r.run(t, false, true)
	if out.Errors == 0 {
		t.Fatal("expected revoke failure")
	}
	group, _ := r.store.GetGroup("g")
	if group.Members != `["alice"]` {
		t.Fatal("failed revoke discarded confirmed membership")
	}
	// Reproduce a subsequent cycle with no new AD entries, as after restart.
	enterpriseRestartState(t, r)
	r.setUsers()
	r.status = 200
	r.resetCalls()
	out = r.run(t, false, true)
	if out.Errors != 0 {
		t.Fatalf("revoke retry failed: %+v", out)
	}
	r.requireCall(t, "PATCH", "/scim/v2/Groups/group-test")
	group, _ = r.store.GetGroup("g")
	if group.Members != "[]" {
		t.Fatalf("revoke not persisted: %s", group.Members)
	}
	r.resetCalls()
	r.run(t, false, true)
	if len(r.calls) != 0 {
		t.Fatal("confirmed revoke repeated")
	}
}
func TestEnterpriseFullSyncFailureDoesNotCreateCheckpoint(t *testing.T) {
	r := enterpriseSetup(t)
	r.setUsers(enterprisePerson("alice", "1", false))
	r.status = 403
	out := r.run(t, false, false)
	if out.Errors == 0 {
		t.Fatal("expected failed full sync")
	}
	mark, _ := r.store.GetHighWaterMark()
	if mark != 0 {
		t.Fatalf("failed initial sync checkpoint=%d", mark)
	}
	r.status = 200
	r.resetCalls()
	r.run(t, false, true)
	r.requireCall(t, "POST", "/scim/v2/Users")
}
func TestEnterpriseTombstoneFailureRetainsCheckpoint(t *testing.T) {
	r := enterpriseSetup(t)
	r.setUsers(enterprisePerson("alice", "1", false))
	r.run(t, false, false)
	r.setUsers(enterprisePerson("bob", "3", false))
	r.directory.mu.Lock()
	r.directory.tombstoneCode = 50
	r.directory.mu.Unlock()
	out := r.run(t, false, true)
	if out.Errors == 0 {
		t.Fatal("tombstone query error not reported")
	}
	mark, _ := r.store.GetHighWaterMark()
	if mark != 1 {
		t.Fatalf("failed tombstone query advanced cursor=%d", mark)
	}
}
func TestEnterpriseDeletedMemberRevokeRetried(t *testing.T) {
	r := enterpriseSetup(t)
	r.setUsers(enterprisePerson("alice", "1", false))
	r.run(t, false, false)
	if err := r.store.UpsertGroup(&state.SyncedGroup{ObjectGUID: "g", CN: "Finance", SCIMGroupID: "group-test", Members: `["former-person"]`}); err != nil {
		t.Fatal(err)
	}
	r.status = 403
	out := r.run(t, false, true)
	if out.Errors == 0 {
		t.Fatal("deleted member revoke not attempted")
	}
	r.status = 200
	r.resetCalls()
	r.run(t, false, true)
	r.requireCall(t, "PATCH", "/scim/v2/Groups/group-test")
}
func TestEnterpriseTombstoneDeleteRetry(t *testing.T) {
	r := enterpriseSetup(t)
	rawGUID := "1234567890abcdef"
	person := enterprisePerson("alice", "1", false)
	for _, attribute := range person.Attributes {
		if attribute.Name == "objectGUID" {
			attribute.Values = []string{rawGUID}
			attribute.ByteValues = [][]byte{[]byte(rawGUID)}
		}
	}
	r.setUsers(person)
	r.run(t, false, false)
	r.setUsers()
	r.directory.mu.Lock()
	r.directory.tombstones = []*goldap.Entry{goldap.NewEntry("CN=deleted,DC=test", map[string][]string{"objectGUID": {rawGUID}, "uSNChanged": {"2"}})}
	r.directory.mu.Unlock()
	r.status = 403
	out := r.run(t, false, true)
	if out.Errors == 0 {
		t.Fatal("expected delete failure")
	}
	mark, _ := r.store.GetHighWaterMark()
	if mark != 1 {
		t.Fatal("failed delete advanced checkpoint")
	}
	enterpriseRestartState(t, r)
	r.status = 200
	r.resetCalls()
	out = r.run(t, false, true)
	if out.Deleted != 1 || out.Errors != 0 {
		t.Fatalf("delete retry: %+v", out)
	}
	r.requireCall(t, "DELETE", "/scim/v2/Users/alice")
	mark, _ = r.store.GetHighWaterMark()
	if mark != 2 {
		t.Fatal("successful tombstone was not checkpointed")
	}
}
func TestEnterpriseMalformedMembershipFailsClosed(t *testing.T) {
	r := enterpriseSetup(t)
	r.setUsers(enterprisePerson("alice", "1", false))
	r.run(t, false, false)
	if err := r.store.UpsertGroup(&state.SyncedGroup{ObjectGUID: "g", CN: "Finance", SCIMGroupID: "group-test", Members: "invalid-json"}); err != nil {
		t.Fatal(err)
	}
	r.setUsers(enterprisePerson("alice", "2", false))
	r.resetCalls()
	out := r.run(t, false, true)
	if out.Errors == 0 {
		t.Fatal("malformed confirmed members silently accepted")
	}
	for _, call := range r.calls {
		if strings.Contains(call.Path, "/Groups/") {
			t.Fatal("malformed state caused group mutation")
		}
	}
}
