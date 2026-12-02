package main

// The antenna modules' rpcd answers the portal only once it has signed in.
//
// Modules used to grant the anonymous session everything the portal does on
// them, /bin/sh included, so anything that could reach a module's rpcd was
// root there: on the main module that meant every account, the customer's
// unprivileged remote SSH (nobody) and admin included. Now each module has a
// login of the portal's own, lrap-portal, whose password only root on the main
// module can read (moduleKeyPath), and the anonymous session may only sign in.
//
// A module that has never met a portal -- new from the factory, or after its
// own factory reset -- still grants the anonymous rights (its firmware ships
// them), so the first portal to reach it sets the login up and closes them
// (provisionModule). After that a keep-settings upgrade keeps the login, and
// the module firmware's first-boot script (subModule/99-lrap-portal-login)
// closes the anonymous rights again.
//
// It all happens below ubusCallJSONAt: a call made with AnonSID to a module on
// the management network gets the module's session instead, so no caller
// changes. Anything else (this unit's own rpcd, another chassis in a mesh)
// keeps the anonymous session as before.

import (
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	moduleLoginUser = "lrap-portal"
	// Asked for at sign-in; a session is renewed a minute before it runs out.
	moduleLoginTTL = time.Hour
	// After a module could be neither signed in to nor set up, it is left on
	// the anonymous session this long before trying again.
	moduleRetryAfter = time.Minute
)

// What the anonymous session may do on a module once the portal's login is
// set up. Also in subModule/99-lrap-portal-login.
const moduleClosedAnonACL = `{
  "unauthenticated": {
    "description": "Signing in only",
    "read": { "ubus": { "session": ["access", "login"] } },
    "write": { "ubus": { "session": ["login"] } }
  }
}`

//go:embed subModule/lrap-portal.json
var moduleLoginACL string

var (
	// Under /etc/lrap-keel, which the firmware keeps through upgrades and
	// factory resets alike (lrap-ops docs/en/FIRMWARE.md): the modules keep
	// their login through an upgrade, so the key must outlive one too.
	moduleKeyPath = "/etc/lrap-keel/portal/module-key"

	moduleManagementNet = func() *net.IPNet {
		_, n, _ := net.ParseCIDR("172.31.255.0/29")
		return n
	}()
	moduleIsManaged = func(ip string) bool {
		host := ip
		if h, _, err := net.SplitHostPort(ip); err == nil {
			host = h
		}
		addr := net.ParseIP(strings.TrimSpace(host))
		return addr != nil && moduleManagementNet.Contains(addr)
	}

	moduleAuthNow       = time.Now
	moduleAuthSleep     = time.Sleep
	moduleProvisionWait = 3 * time.Second

	moduleAuthMu   sync.Mutex
	moduleLocks    = map[string]*sync.Mutex{}
	moduleSessions = map[string]moduleSession{}
	moduleKeyMu    sync.Mutex
)

type moduleSession struct {
	sid     string // AnonSID while waiting to retry
	expires time.Time
}

// ubusCallJSONAt calls a remote rpcd. See the top of this file for what
// happens to AnonSID on the way.
func ubusCallJSONAt(ip, sid, object, method string, params map[string]any) (map[string]any, error) {
	if sid != AnonSID || !moduleIsManaged(ip) {
		return ubusCallJSONAtRaw(ip, sid, object, method, params)
	}
	s := moduleSID(ip)
	res, err := ubusCallJSONAtRaw(ip, s, object, method, params)
	if s == AnonSID || !ubusDenied(err) {
		return res, err
	}
	// Refused. Either the session is gone (the module restarted rpcd, or
	// rebooted), and signing in again helps, or the call is one the login
	// may not make, which some callers try before a fallback.
	if _, probe := ubusCallJSONAtRaw(ip, s, "session", "access", nil); probe != nil {
		forgetModuleSession(ip, s)
		if s = moduleSID(ip); s != AnonSID {
			res, err = ubusCallJSONAtRaw(ip, s, object, method, params)
			if !ubusDenied(err) {
				return res, err
			}
		}
	}
	// Not allowed signed in: firmware without lrap-portal.json, which still
	// grants these rights anonymously; on any other module this is refused too.
	return ubusCallJSONAtRaw(ip, AnonSID, object, method, params)
}

// ubusDenied: rpcd refused the call (6, permission denied), or uhttpd refused
// the session (JSON-RPC -32002, access denied).
func ubusDenied(err error) bool {
	if err == nil {
		return false
	}
	if code, ok := ubusErrCode(err); ok && code == 6 {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "-32002") || strings.Contains(s, "Access denied")
}

func moduleLock(ip string) *sync.Mutex {
	moduleAuthMu.Lock()
	defer moduleAuthMu.Unlock()
	l := moduleLocks[ip]
	if l == nil {
		l = &sync.Mutex{}
		moduleLocks[ip] = l
	}
	return l
}

func forgetModuleSession(ip, sid string) {
	moduleAuthMu.Lock()
	defer moduleAuthMu.Unlock()
	if s, ok := moduleSessions[ip]; ok && s.sid == sid {
		delete(moduleSessions, ip)
	}
}

func rememberModuleSession(ip string, s moduleSession) {
	moduleAuthMu.Lock()
	defer moduleAuthMu.Unlock()
	moduleSessions[ip] = s
}

func cachedModuleSession(ip string) (string, bool) {
	moduleAuthMu.Lock()
	defer moduleAuthMu.Unlock()
	s, ok := moduleSessions[ip]
	if !ok || !moduleAuthNow().Before(s.expires) {
		return "", false
	}
	return s.sid, true
}

// moduleSID returns a session for the module at ip: signed in as lrap-portal,
// setting the login up first if the module has none yet, or AnonSID if
// neither works (the caller's own call then reports what went wrong).
func moduleSID(ip string) string {
	l := moduleLock(ip)
	l.Lock()
	defer l.Unlock()

	if sid, ok := cachedModuleSession(ip); ok {
		return sid
	}
	key, err := portalModuleKey()
	if err != nil {
		log.Printf("[modules] no portal key, using the anonymous session: %v", err)
		return AnonSID
	}
	sid, err := moduleLogin(ip, key)
	if err == nil {
		return sid
	}
	if !ubusDenied(err) {
		// Unreachable, rebooting: nothing to set up. Try again on the next call.
		return AnonSID
	}
	if err := provisionModule(ip, key); err != nil {
		log.Printf("[modules] %s: cannot sign in, and it would not let the portal set up its login: %v", ip, err)
		rememberModuleSession(ip, moduleSession{sid: AnonSID, expires: moduleAuthNow().Add(moduleRetryAfter)})
		return AnonSID
	}
	for i := 0; i < 5; i++ {
		moduleAuthSleep(moduleProvisionWait)
		if sid, err = moduleLogin(ip, key); err == nil {
			log.Printf("[modules] %s: portal login set up; anonymous access closed", ip)
			return sid
		}
	}
	log.Printf("[modules] %s: portal login set up, but signing in still fails: %v", ip, err)
	rememberModuleSession(ip, moduleSession{sid: AnonSID, expires: moduleAuthNow().Add(moduleRetryAfter)})
	return AnonSID
}

func moduleLogin(ip, key string) (string, error) {
	res, err := ubusCallJSONAtRaw(ip, AnonSID, "session", "login", map[string]any{
		"username": moduleLoginUser,
		"password": key,
		"timeout":  int(moduleLoginTTL / time.Second),
	})
	if err != nil {
		return "", err
	}
	sid, _ := res["ubus_rpc_session"].(string)
	if sid == "" || sid == AnonSID {
		return "", fmt.Errorf("no session in the login answer")
	}
	ttl := moduleLoginTTL
	if t, ok := res["expires"].(float64); ok && t > 0 {
		ttl = time.Duration(t) * time.Second
	}
	rememberModuleSession(ip, moduleSession{sid: sid, expires: moduleAuthNow().Add(ttl - time.Minute)})
	return sid, nil
}

// portalModuleKey is the lrap-portal password every module of this unit gets: made
// once, readable by root only, never logged.
func portalModuleKey() (string, error) {
	moduleKeyMu.Lock()
	defer moduleKeyMu.Unlock()
	if raw, err := os.ReadFile(moduleKeyPath); err == nil {
		if k := strings.TrimSpace(string(raw)); len(k) >= 32 && isHex(k) {
			return k, nil
		}
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	k := hex.EncodeToString(b)
	if err := os.MkdirAll(filepath.Dir(moduleKeyPath), 0o700); err != nil {
		return "", err
	}
	tmp := moduleKeyPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(k+"\n"), 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, moduleKeyPath); err != nil {
		return "", err
	}
	return k, nil
}

func isHex(s string) bool {
	return strings.Trim(strings.ToLower(s), "0123456789abcdef") == ""
}

// provisionModule sets up the portal's login on a module that still takes
// anonymous calls, and closes those: an account lrap-portal with no shell, the
// rights in lrap-portal.json, an rpcd login checked against that account, and
// an anonymous ACL that only signs in. rpcd restarts after the answer is sent.
func provisionModule(ip, key string) error {
	if !isHex(key) || strings.Contains(moduleLoginACL, "LRAP_ACL") || strings.Contains(moduleClosedAnonACL, "LRAP_ACL") {
		return fmt.Errorf("refusing to build the setup script")
	}
	script := `set -e
grep -q '^lrap-portal:' /etc/group || echo 'lrap-portal:x:9000:' >> /etc/group
grep -q '^lrap-portal:' /etc/passwd || echo 'lrap-portal:x:9000:9000:LRAP portal:/var/empty:/bin/false' >> /etc/passwd
grep -q '^lrap-portal:' /etc/shadow || echo 'lrap-portal:*:0:0:99999:7:::' >> /etc/shadow
printf '%s\n%s\n' '` + key + `' '` + key + `' | passwd lrap-portal >/dev/null 2>&1
cat > /usr/share/rpcd/acl.d/lrap-portal.json <<'LRAP_ACL'
` + strings.TrimSpace(moduleLoginACL) + `
LRAP_ACL
uci -q delete rpcd.lrap_portal || true
uci set rpcd.lrap_portal=login
uci set rpcd.lrap_portal.username='lrap-portal'
uci set rpcd.lrap_portal.password='$p$lrap-portal'
uci add_list rpcd.lrap_portal.read='lrap-portal'
uci add_list rpcd.lrap_portal.write='lrap-portal'
uci commit rpcd
cat > /usr/share/rpcd/acl.d/unauthenticated.json <<'LRAP_ACL'
` + moduleClosedAnonACL + `
LRAP_ACL
( sleep 1; /etc/init.d/rpcd restart ) >/dev/null 2>&1 </dev/null &
`
	res, err := ubusCallJSONAtRaw(ip, AnonSID, "file", "exec", map[string]any{
		"command": "/bin/sh",
		"params":  []string{"-c", script},
	})
	if err != nil {
		return err
	}
	if code, _ := res["code"].(float64); code != 0 {
		return fmt.Errorf("setup script exited %d: %s", int(code), strings.TrimSpace(fmt.Sprint(res["stderr"])))
	}
	return nil
}
