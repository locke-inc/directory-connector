package tests

// Public connector acceptance tests use synthetic local protocol fixtures.
// LDAP speaks BER on loopback; SCIM uses an HTTP fixture; SQLite is disposable.
import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	ber "github.com/go-asn1-ber/asn1-ber"
	goldap "github.com/go-ldap/ldap/v3"
	"github.com/locke-inc/directory-connector/internal/config"
	directory "github.com/locke-inc/directory-connector/internal/ldap"
	"github.com/locke-inc/directory-connector/internal/relay"
	"github.com/locke-inc/directory-connector/internal/scim"
	"github.com/locke-inc/directory-connector/internal/state"
	engine "github.com/locke-inc/directory-connector/internal/sync"
)

type enterpriseDirectory struct {
	mu            sync.Mutex
	users         []*goldap.Entry
	groups        []*goldap.Entry
	tombstones    []*goldap.Entry
	tombstoneCode int64
	searchCode    int64
}

func enterpriseString(v string) *ber.Packet {
	return ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, v, "")
}
func enterpriseMessage(id int64, op *ber.Packet) []byte {
	p := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "")
	p.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, id, ""))
	p.AppendChild(op)
	return p.Bytes()
}
func enterpriseResult(tag ber.Tag, code int64) *ber.Packet {
	p := ber.Encode(ber.ClassApplication, ber.TypeConstructed, tag, nil, "")
	p.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, code, ""))
	p.AppendChild(enterpriseString(""))
	p.AppendChild(enterpriseString(""))
	return p
}
func enterpriseLDAP(t *testing.T) (*enterpriseDirectory, config.LDAPConfig) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := &enterpriseDirectory{}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, e := l.Accept()
			if e != nil {
				return
			}
			go func() {
				defer c.Close()
				for {
					p, e := ber.ReadPacket(c)
					if e != nil {
						return
					}
					id := p.Children[0].Value.(int64)
					op := p.Children[1]
					switch op.Tag {
					case goldap.ApplicationBindRequest:
						dn := op.Children[1].Value.(string)
						pw := string(op.Children[2].Data.Bytes())
						code := int64(0)
						if dn == "CN=service,DC=test" {
							if pw != "service-only" {
								code = 49
							}
						} else {
							switch pw {
							case "correct":
							case "expired":
								code = 19
							default:
								code = 49
							}
						}
						c.Write(enterpriseMessage(id, enterpriseResult(goldap.ApplicationBindResponse, code)))
					case goldap.ApplicationSearchRequest:
						d.mu.Lock()
						entries := append([]*goldap.Entry(nil), d.users...)
						code := d.searchCode
						filter, _ := goldap.DecompileFilter(op.Children[6])
						if filter == "(objectClass=group)" {
							entries = append([]*goldap.Entry(nil), d.groups...)
						}
						if strings.Contains(filter, "isDeleted=TRUE") {
							entries = append([]*goldap.Entry(nil), d.tombstones...)
							if d.tombstoneCode != 0 {
								code = d.tombstoneCode
							}
						}
						if match := regexp.MustCompile(`uSNChanged>=(\d+)`).FindStringSubmatch(filter); len(match) == 2 {
							minimum, _ := strconv.ParseInt(match[1], 10, 64)
							filtered := entries[:0]
							for _, entry := range entries {
								usn, _ := strconv.ParseInt(entry.GetAttributeValue("uSNChanged"), 10, 64)
								if usn >= minimum {
									filtered = append(filtered, entry)
								}
							}
							entries = filtered
						}
						if !strings.Contains(filter, "uSNChanged") && filter != "(objectClass=group)" && filter != "(objectClass=user)" && len(entries) > 1 {
							entries = entries[:1]
						}
						d.mu.Unlock()
						if code == 0 {
							for _, entry := range entries {
								out := ber.Encode(ber.ClassApplication, ber.TypeConstructed, goldap.ApplicationSearchResultEntry, nil, "")
								out.AppendChild(enterpriseString(entry.DN))
								attrs := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "")
								for _, a := range entry.Attributes {
									pair := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "")
									pair.AppendChild(enterpriseString(a.Name))
									vals := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSet, nil, "")
									for _, v := range a.Values {
										vals.AppendChild(enterpriseString(v))
									}
									pair.AppendChild(vals)
									attrs.AppendChild(pair)
								}
								out.AppendChild(attrs)
								c.Write(enterpriseMessage(id, out))
							}
						}
						c.Write(enterpriseMessage(id, enterpriseResult(goldap.ApplicationSearchResultDone, code)))
					default:
						return
					}
				}
			}()
		}
	}()
	return d, config.LDAPConfig{Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port, Plaintext: true, BindDN: "CN=service,DC=test", BindPassword: "service-only", BaseDN: "DC=test"}
}
func enterprisePerson(name, usn string, disabled bool, groups ...string) *goldap.Entry {
	uac := "512"
	if disabled {
		uac = "514"
	}
	return goldap.NewEntry("CN="+name+",DC=test", map[string][]string{"objectGUID": {"guid-" + name}, "sAMAccountName": {name}, "mail": {name + "@example.test"}, "givenName": {name}, "sn": {"Test"}, "uSNChanged": {usn}, "userAccountControl": {uac}, "memberOf": groups})
}
func TestEnterpriseRelayADBind(t *testing.T) {
	d, cfg := enterpriseLDAP(t)
	d.users = []*goldap.Entry{enterprisePerson("alice", "1", false)}
	h := relay.NewHandler(cfg)
	for _, tc := range []struct {
		name, password   string
		success, expired bool
	}{{"valid", "correct", true, false}, {"wrong", "incorrect", false, false}, {"expired", "expired", false, true}, {"empty", "", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			r := h.HandleChallenge(context.Background(), relay.AuthChallenge{ChallengeID: "challenge-" + tc.name, Personame: "alice", Password: tc.password})
			if r.Success != tc.success || r.Expired != tc.expired || r.ChallengeID != "challenge-"+tc.name {
				t.Fatalf("unexpected bind result: %+v", r)
			}
		})
	}
	t.Run("service account rejected", func(t *testing.T) {
		bad := cfg
		bad.BindPassword = "wrong"
		r := relay.NewHandler(bad).HandleChallenge(context.Background(), relay.AuthChallenge{ChallengeID: "bad-service", Personame: "alice", Password: "correct"})
		if r.Success || r.Error == "" {
			t.Fatal("invalid service account must fail closed")
		}
	})
}

type enterpriseSCIMCall struct {
	Method, Path string
	Body         map[string]interface{}
}
type enterpriseRig struct {
	directory *enterpriseDirectory
	store     *state.Store
	client    *directory.Client
	scim      *scim.Client
	calls     []enterpriseSCIMCall
	status    int
	storePath string
	mu        sync.Mutex
}

func enterpriseSetup(t *testing.T) *enterpriseRig {
	t.Helper()
	d, cfg := enterpriseLDAP(t)
	lc, err := directory.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lc.Close)
	storePath := filepath.Join(t.TempDir(), "state.db")
	s, err := state.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	r := &enterpriseRig{directory: d, store: s, client: lc, status: 200, storePath: storePath}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if q.Header.Get("Authorization") != "Bearer synthetic-token" {
			t.Error("SCIM missing token")
		}
		if q.Header.Get("Content-Type") != "application/scim+json" {
			t.Error("SCIM content type")
		}
		call := enterpriseSCIMCall{Method: q.Method, Path: q.URL.Path}
		if q.Body != nil {
			json.NewDecoder(q.Body).Decode(&call.Body)
		}
		r.calls = append(r.calls, call)
		w.Header().Set("Content-Type", "application/scim+json")
		w.WriteHeader(r.status)
		fmt.Fprint(w, `{"id":"group-test"}`)
	}))
	t.Cleanup(server.Close)
	r.scim = scim.NewClient(config.LockeConfig{APIURL: server.URL, SCIMToken: "synthetic-token"})
	return r
}
func (r *enterpriseRig) run(t *testing.T, dry bool, incremental bool) *engine.Result {
	t.Helper()
	e := engine.NewEngine(r.client, r.scim, r.store, config.SyncConfig{UserFilter: "(objectClass=user)", GroupFilter: "(objectClass=group)"}, config.MappingConfig{UserIDFormat: "base64"}, dry)
	var out *engine.Result
	var err error
	if incremental {
		out, err = e.IncrementalSync()
	} else {
		out, err = e.FullSync()
	}
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func (r *enterpriseRig) setUsers(users ...*goldap.Entry) {
	r.directory.mu.Lock()
	r.directory.users = users
	r.directory.mu.Unlock()
}

const enterpriseGroupDN = "CN=Finance,DC=test"
const enterpriseGroupRawID = "0123456789abcdef"

var enterpriseGroupID = directory.FormatObjectGUID([]byte(enterpriseGroupRawID), "base64")

func (r *enterpriseRig) seedGroup(t *testing.T, members string) {
	t.Helper()
	r.directory.mu.Lock()
	r.directory.groups = []*goldap.Entry{goldap.NewEntry(enterpriseGroupDN, map[string][]string{
		"cn": {"Finance"}, "objectGUID": {enterpriseGroupRawID},
	})}
	r.directory.mu.Unlock()
	if err := r.store.UpsertGroup(&state.SyncedGroup{
		ObjectGUID: enterpriseGroupID, CN: "Finance", SCIMGroupID: "group-test", Members: members,
	}); err != nil {
		t.Fatal(err)
	}
}

func (r *enterpriseRig) resetCalls() { r.mu.Lock(); r.calls = nil; r.mu.Unlock() }
func (r *enterpriseRig) requireCall(t *testing.T, method, path string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.calls {
		if c.Method == method && c.Path == path {
			return
		}
	}
	t.Fatalf("missing %s %s, calls: %+v", method, path, r.calls)
}
func TestEnterpriseProvisioningLifecycle(t *testing.T) {
	r := enterpriseSetup(t)
	r.setUsers(enterprisePerson("alice", "1", false))
	if out := r.run(t, false, false); out.Created != 1 || out.Errors != 0 {
		t.Fatalf("create: %+v", out)
	}
	r.requireCall(t, "POST", "/scim/v2/Users")
	r.resetCalls()
	r.run(t, false, false)
	if len(r.calls) != 0 {
		t.Fatal("unchanged directory must not write")
	}
	r.setUsers(enterprisePerson("alice", "2", true))
	out := r.run(t, false, true)
	if out.Disabled != 1 {
		t.Fatalf("disable: %+v", out)
	}
	r.requireCall(t, "PATCH", "/scim/v2/Users/alice")
	r.resetCalls()
	r.setUsers(enterprisePerson("alice", "3", false))
	r.run(t, false, true)
	r.requireCall(t, "PATCH", "/scim/v2/Users/alice")
	r.resetCalls()
	r.setUsers()
	r.run(t, false, false)
	r.requireCall(t, "DELETE", "/scim/v2/Users/alice")
	u, err := r.store.GetUser("guid-alice")
	if err != nil || u != nil {
		t.Fatal("delete not reconciled")
	}
}
func TestEnterpriseDryRunPreservesState(t *testing.T) {
	r := enterpriseSetup(t)
	r.setUsers(enterprisePerson("alice", "10", false))
	out := r.run(t, true, false)
	if out.Created != 1 || len(r.calls) != 0 {
		t.Fatalf("dry run: %+v", out)
	}
	users, err := r.store.GetAllUsers()
	if err != nil || len(users) != 0 {
		t.Fatal("dry run changed users")
	}
	mark, err := r.store.GetHighWaterMark()
	if err != nil || mark != 0 {
		t.Fatal("dry run advanced checkpoint")
	}
}
func TestEnterpriseLDAPFailureNeverDeletes(t *testing.T) {
	r := enterpriseSetup(t)
	r.setUsers(enterprisePerson("alice", "1", false))
	r.run(t, false, false)
	r.resetCalls()
	r.directory.mu.Lock()
	r.directory.searchCode = 50
	r.directory.mu.Unlock()
	e := engine.NewEngine(r.client, r.scim, r.store, config.SyncConfig{UserFilter: "(objectClass=user)"}, config.MappingConfig{}, false)
	if _, err := e.FullSync(); err == nil {
		t.Fatal("expected directory failure")
	}
	if len(r.calls) != 0 {
		t.Fatal("LDAP failure caused SCIM writes")
	}
}
func TestEnterpriseFailedIncrementalRetried(t *testing.T) {
	r := enterpriseSetup(t)
	r.setUsers(enterprisePerson("alice", "1", false))
	r.run(t, false, false)
	r.setUsers(enterprisePerson("bob", "2", false))
	r.status = 403
	out := r.run(t, false, true)
	if out.Errors == 0 {
		t.Fatal("failure not reported")
	}
	r.status = 200
	r.resetCalls()
	mark, _ := r.store.GetHighWaterMark()
	if mark >= 2 {
		t.Fatalf("failed provisioning advanced USN to %s; next AD query skips this person permanently", strconv.FormatInt(mark, 10))
	}
}
func TestEnterpriseGroupFailureRetried(t *testing.T) {
	r := enterpriseSetup(t)
	r.setUsers(enterprisePerson("alice", "1", false, "CN=Finance,DC=test"))
	r.run(t, false, false)
	r.seedGroup(t, "[]")
	r.status = 403
	r.run(t, false, false)
	r.status = 200
	r.resetCalls()
	r.run(t, false, false)
	r.requireCall(t, "PATCH", "/scim/v2/Groups/group-test")
}

func TestEnterpriseRelaySSEToADRoundTrip(t *testing.T) {
	d, cfg := enterpriseLDAP(t)
	d.users = []*goldap.Entry{enterprisePerson("alice", "1", false)}
	results := make(chan relay.AuthResult, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-relay-token" {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/api/connector/auth-stream":
			if r.Header.Get("Accept") != "text/event-stream" {
				t.Error("missing SSE Accept")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, ch := range []relay.AuthChallenge{{ChallengeID: "valid", Personame: "alice", Password: "correct"}, {ChallengeID: "invalid", Personame: "alice", Password: "wrong"}} {
				body, _ := json.Marshal(ch)
				fmt.Fprintf(w, "id: %s\nevent: auth_challenge\ndata: %s\n\n", ch.ChallengeID, body)
				w.(http.Flusher).Flush()
			}
			<-r.Context().Done()
		case "/api/connector/auth-result":
			var result relay.AuthResult
			if err := json.NewDecoder(r.Body).Decode(&result); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			results <- result
			w.WriteHeader(200)
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler := relay.NewHandler(cfg)
	client := relay.NewClient(config.RelayConfig{StreamEndpoint: server.URL + "/api/connector/auth-stream", ResultEndpoint: server.URL + "/api/connector/auth-result"}, "synthetic-relay-token", handler.HandleChallenge)
	done := make(chan struct{})
	go func() { client.Run(ctx); close(done) }()
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case result := <-results:
			if result.Success != (result.ChallengeID == "valid") {
				t.Fatalf("incorrect auth result: %+v", result)
			}
			seen[result.ChallengeID] = true
		case <-ctx.Done():
			t.Fatal("SSE/AD callback timed out")
		}
	}
	if !seen["valid"] || !seen["invalid"] {
		t.Fatal("lost or duplicate callback")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("relay did not stop")
	}
}

func TestEnterpriseMembershipOnlyChange(t *testing.T) {
	r := enterpriseSetup(t)
	r.setUsers(enterprisePerson("alice", "1", false))
	r.run(t, false, false)
	r.seedGroup(t, "[]")
	r.resetCalls()
	r.setUsers(enterprisePerson("alice", "2", false, "CN=Finance,DC=test"))
	r.run(t, false, true)
	r.requireCall(t, "PATCH", "/scim/v2/Groups/group-test")
	r.resetCalls()
	r.setUsers(enterprisePerson("alice", "3", false))
	r.run(t, false, true)
	r.requireCall(t, "PATCH", "/scim/v2/Groups/group-test")
}

func TestEnterpriseMembershipUsesExactDirectoryGroup(t *testing.T) {
	r := enterpriseSetup(t)
	r.setUsers(enterprisePerson("alice", "1", false, "CN=Finance,OU=Other,DC=test"))
	r.run(t, false, false)
	r.seedGroup(t, "[]")
	r.resetCalls()

	r.run(t, false, true)
	if len(r.calls) != 0 {
		t.Fatal("the same common name in another OU must not cause a membership write")
	}

	r.setUsers(enterprisePerson("alice", "2", false, "cn=finance,dc=test"))
	r.run(t, false, true)
	r.requireCall(t, "PATCH", "/scim/v2/Groups/group-test")
}
