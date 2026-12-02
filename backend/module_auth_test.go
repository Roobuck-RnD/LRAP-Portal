package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeModule is an antenna module's rpcd behind uhttpd, as far as the portal
// sees it.
type fakeModule struct {
	mu          sync.Mutex
	provisioned bool   // has the lrap_portal login
	key         string // its password
	anonOpen    bool   // the anonymous session still has the portal's rights
	loginRights bool   // lrap-portal.json is present
	sessions    map[string]bool
	logins      int // attempts
	setups      int
	n           int
}

func (f *fakeModule) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     any   `json:"id"`
		Params []any `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	sid, _ := req.Params[0].(string)
	object, _ := req.Params[1].(string)
	method, _ := req.Params[2].(string)
	args, _ := req.Params[3].(map[string]any)

	f.mu.Lock()
	defer f.mu.Unlock()
	result := func(v ...any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": v})
	}
	denied := func() {
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32002, "message": "Access denied"}})
	}
	signedIn := sid != AnonSID && f.sessions[sid]

	switch {
	case object == "session" && method == "login":
		f.logins++
		if f.provisioned && args["password"] == f.key {
			f.n++
			s := fmt.Sprintf("%032x", f.n)
			f.sessions[s] = true
			result(0, map[string]any{"ubus_rpc_session": s, "expires": 3600})
			return
		}
		result(6)
	case object == "session" && method == "access":
		if signedIn {
			result(0, map[string]any{"access": true})
			return
		}
		denied()
	case object == "file" && method == "exec" && sid == AnonSID:
		if !f.anonOpen {
			denied()
			return
		}
		params, _ := args["params"].([]any)
		script := ""
		if len(params) == 2 {
			script, _ = params[1].(string)
		}
		if strings.Contains(script, "rpcd.lrap_portal=login") {
			m := regexp.MustCompile(`printf '%s\\n%s\\n' '([0-9a-f]+)'`).FindStringSubmatch(script)
			if m == nil {
				result(0, map[string]any{"code": 1})
				return
			}
			f.setups++
			f.provisioned, f.key, f.anonOpen, f.loginRights = true, m[1], false, true
			f.sessions = map[string]bool{} // rpcd restarts
			result(0, map[string]any{"code": 0})
			return
		}
		result(0, map[string]any{"code": 0, "stdout": "anon"})
	case object == "system" && method == "board":
		if signedIn && f.loginRights {
			result(0, map[string]any{"hostname": "via-login"})
			return
		}
		if sid == AnonSID && f.anonOpen {
			result(0, map[string]any{"hostname": "via-anon"})
			return
		}
		denied()
	default:
		denied()
	}
}

func withFakeModule(t *testing.T, f *fakeModule) string {
	t.Helper()
	if f.sessions == nil {
		f.sessions = map[string]bool{}
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	oldManaged, oldKey, oldSleep := moduleIsManaged, moduleKeyPath, moduleAuthSleep
	moduleIsManaged = func(string) bool { return true }
	moduleKeyPath = filepath.Join(t.TempDir(), "portal", "module-key")
	moduleAuthSleep = func(time.Duration) {}
	moduleAuthMu.Lock()
	moduleSessions = map[string]moduleSession{}
	moduleAuthMu.Unlock()
	t.Cleanup(func() {
		moduleIsManaged, moduleKeyPath, moduleAuthSleep = oldManaged, oldKey, oldSleep
		moduleAuthMu.Lock()
		moduleSessions = map[string]moduleSession{}
		moduleAuthMu.Unlock()
	})
	return strings.TrimPrefix(srv.URL, "http://")
}

func hostname(t *testing.T, ip string) (string, error) {
	t.Helper()
	res, err := ubusCallJSONAt(ip, AnonSID, "system", "board", nil)
	if err != nil {
		return "", err
	}
	s, _ := res["hostname"].(string)
	return s, nil
}

func TestModuleFirstContactSetsUpLoginAndClosesAnonymous(t *testing.T) {
	f := &fakeModule{anonOpen: true}
	ip := withFakeModule(t, f)

	got, err := hostname(t, ip)
	if err != nil || got != "via-login" {
		t.Fatalf("hostname = %q, %v; want via-login", got, err)
	}
	key, _ := os.ReadFile(moduleKeyPath)
	if !f.provisioned || f.anonOpen || f.key != strings.TrimSpace(string(key)) || f.setups != 1 {
		t.Fatalf("module after first contact: provisioned=%v anonOpen=%v setups=%d key matches=%v",
			f.provisioned, f.anonOpen, f.setups, f.key == strings.TrimSpace(string(key)))
	}
	if len(f.key) != 48 {
		t.Fatalf("key length %d", len(f.key))
	}
}

func TestModuleSessionIsReused(t *testing.T) {
	f := &fakeModule{}
	ip := withFakeModule(t, f)
	key, err := portalModuleKey()
	if err != nil {
		t.Fatal(err)
	}
	f.provisioned, f.key, f.loginRights = true, key, true

	for i := 0; i < 3; i++ {
		if got, err := hostname(t, ip); err != nil || got != "via-login" {
			t.Fatalf("call %d: %q, %v", i, got, err)
		}
	}
	if f.logins != 1 || f.setups != 0 {
		t.Fatalf("logins=%d setups=%d, want 1 and 0", f.logins, f.setups)
	}
}

func TestModuleSignsInAgainWhenSessionIsGone(t *testing.T) {
	f := &fakeModule{}
	ip := withFakeModule(t, f)
	key, _ := portalModuleKey()
	f.provisioned, f.key, f.loginRights = true, key, true

	if _, err := hostname(t, ip); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.sessions = map[string]bool{} // the module rebooted
	f.mu.Unlock()
	if got, err := hostname(t, ip); err != nil || got != "via-login" {
		t.Fatalf("after reboot: %q, %v", got, err)
	}
	if f.logins != 2 {
		t.Fatalf("logins=%d, want 2", f.logins)
	}
}

func TestModuleOffTheManagementNetworkStaysAnonymous(t *testing.T) {
	f := &fakeModule{anonOpen: true}
	ip := withFakeModule(t, f)
	moduleIsManaged = func(string) bool { return false }

	if got, err := hostname(t, ip); err != nil || got != "via-anon" {
		t.Fatalf("%q, %v; want via-anon", got, err)
	}
	if f.logins != 0 || f.setups != 0 {
		t.Fatalf("logins=%d setups=%d, want none", f.logins, f.setups)
	}
}

func TestModuleClosedToAnotherKeyIsRefusedAndNotHammered(t *testing.T) {
	f := &fakeModule{provisioned: true, key: strings.Repeat("ab", 24), loginRights: true}
	ip := withFakeModule(t, f)

	if _, err := hostname(t, ip); err == nil || !ubusDenied(err) {
		t.Fatalf("err = %v, want refused", err)
	}
	if _, err := hostname(t, ip); err == nil {
		t.Fatal("second call succeeded")
	}
	if f.logins != 1 || f.setups != 0 {
		t.Fatalf("logins=%d setups=%d, want 1 and 0", f.logins, f.setups)
	}
}

func TestModuleLoginWithoutRightsFallsBackToAnonymous(t *testing.T) {
	f := &fakeModule{anonOpen: true}
	ip := withFakeModule(t, f)
	key, _ := portalModuleKey()
	f.provisioned, f.key, f.loginRights = true, key, false // firmware without lrap-portal.json

	if got, err := hostname(t, ip); err != nil || got != "via-anon" {
		t.Fatalf("%q, %v; want via-anon", got, err)
	}
	if f.logins != 1 {
		t.Fatalf("logins=%d, want 1 (no sign-in loop)", f.logins)
	}
}

func TestModuleKeyIsMadeOnceAndKept(t *testing.T) {
	withFakeModule(t, &fakeModule{})
	a, err := portalModuleKey()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := portalModuleKey()
	if a != b || len(a) != 48 || !isHex(a) {
		t.Fatalf("keys %q %q", a, b)
	}
}

// The module's first-boot script closes the anonymous session to exactly what
// the portal closes it to.
func TestModuleClosedACLMatchesFirmwareScript(t *testing.T) {
	raw, err := os.ReadFile("subModule/99-lrap-portal-login")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)<<'LRAP_ACL'\n(.*?)\nLRAP_ACL`).FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatal("no ACL in the script")
	}
	var a, b any
	if err := json.Unmarshal([]byte(m[1]), &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(moduleClosedAnonACL), &b); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("script ACL %v differs from moduleClosedAnonACL %v", a, b)
	}
}

// Signed in, the portal may do exactly what it could do anonymously before,
// so every feature that reaches a module keeps working.
func TestModuleLoginRightsAreTheOldAnonymousRights(t *testing.T) {
	read := func(path, group string) map[string]any {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		g := doc[group]
		delete(g, "description")
		return g
	}
	old := read("subModule/unauthenticated.json", "unauthenticated")
	now := read("subModule/lrap-portal.json", "lrap-portal")
	if !reflect.DeepEqual(old, now) {
		t.Fatalf("lrap-portal rights %v differ from the module's anonymous rights %v", now, old)
	}
}
