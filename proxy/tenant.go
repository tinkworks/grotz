package main

// A key for each tenant, with nothing stored for any of them (#70). A tenant is a repository, owner/repo.
// Its key is derived from GROTZ_ROOT and its name, so whoever has the root can hand keys out, and a call
// that names its tenant in x-grotz-tenant is checked by deriving the key again. What a tenant may write is
// in action.go.

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	tenantHeader = "x-grotz-tenant"
	rootEnv      = "GROTZ_ROOT"
	revokedEnv   = "GROTZ_REVOKED"
	maxTenant    = 200
	// Another version here changes every tenant's key.
	keyContext = "grotz-key/v1/"
	// The generation of a tenant none of whose keys works.
	noGeneration = -1
)

// tenants is what the keys of calls are checked against.
type tenants struct {
	legacy  [32]byte         // the SHA-256 of GROTZ_KEY
	root    []byte           // nil without GROTZ_ROOT: then there is only the legacy tenant
	revoked map[string]int64 // the one generation that works, or noGeneration; 0 for who isn't here
}

// readTenants fails rather than let anything run open, or with a list it doesn't understand.
func readTenants() (*tenants, error) {
	legacy, err := readKey()
	if err != nil {
		return nil, err
	}
	t := &tenants{legacy: legacy}
	if root := os.Getenv(rootEnv); root != "" {
		if len(root) < 32 || strings.TrimSpace(root) != root {
			return nil, errors.New(rootEnv + " must have at least 32 characters, with no spaces around them")
		}
		// Everybody with the shared key could derive every tenant's.
		if root == os.Getenv("GROTZ_KEY") {
			return nil, errors.New(rootEnv + " must not be GROTZ_KEY")
		}
		t.root = []byte(root)
	}
	t.revoked, err = parseRevoked(os.Getenv(revokedEnv))
	return t, err
}

// parseRevoked reads GROTZ_REVOKED: owner/repo (no key works) and owner/repo=N (only the key of generation N
// does), with commas between them. It doesn't repeat what it can't read, which may be a secret in the
// wrong place.
func parseRevoked(list string) (map[string]int64, error) {
	revoked := map[string]int64{}
	if list == "" {
		return revoked, nil
	}
	for i, item := range strings.Split(list, ",") {
		tenant, number, numbered := strings.Cut(item, "=")
		if !validTenant(tenant) {
			return nil, fmt.Errorf("%s: entry %d is not owner/repo or owner/repo=N", revokedEnv, i+1)
		}
		if _, twice := revoked[tenant]; twice {
			return nil, fmt.Errorf("%s: entry %d names a tenant a second time", revokedEnv, i+1)
		}
		generation := int64(noGeneration)
		if numbered {
			n, err := strconv.ParseInt(number, 10, 32)
			// Only the plain form: no sign, no zeros in front.
			if err != nil || n < 0 || strconv.FormatInt(n, 10) != number {
				return nil, fmt.Errorf("%s: entry %d has no proper generation after the =", revokedEnv, i+1)
			}
			generation = n
		}
		revoked[tenant] = generation
	}
	return revoked, nil
}

// validTenant says whether name is owner/repo, both of letters, digits, '.', '_' and '-'.
func validTenant(name string) bool {
	owner, repo, ok := strings.Cut(name, "/")
	if !ok || owner == "" || repo == "" || len(name) > maxTenant {
		return false
	}
	for _, c := range []byte(owner + repo) {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// deriveKey is the key of a tenant's generation. A name has no '#', so no two messages are the same.
func deriveKey(root []byte, tenant string, generation int64) string {
	message := keyContext + tenant
	if generation > 0 {
		message += "#" + strconv.FormatInt(generation, 10)
	}
	mac := hmac.New(sha256.New, root)
	mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}

// authenticate returns who is calling, and false if the call doesn't prove it. A call that names a
// tenant is never taken for the legacy one, whatever its key.
func (t *tenants) authenticate(r *http.Request) (string, bool) {
	names, named := r.Header[http.CanonicalHeaderKey(tenantHeader)]
	if !named {
		return legacyTenant, keyOK(t.legacy, r)
	}
	// Of two names or two keys, somebody else could take the other one.
	if len(names) != 1 || !validTenant(names[0]) || t.root == nil {
		return "", false
	}
	keys := r.Header[http.CanonicalHeaderKey(keyHeader)]
	if len(keys) != 1 {
		return "", false
	}
	tenant := names[0]
	generation := t.revoked[tenant]
	// Hashing first makes both sides the same length, as in keyOK.
	want := sha256.Sum256([]byte(deriveKey(t.root, tenant, max(generation, 0))))
	got := sha256.Sum256([]byte(keys[0]))
	ok := subtle.ConstantTimeCompare(got[:], want[:]) == 1
	return tenant, ok && generation != noGeneration
}

// admit returns the call with its tenant in the context, or refuses it and returns nil.
func (t *tenants) admit(w http.ResponseWriter, r *http.Request) *http.Request {
	tenant, ok := t.authenticate(r)
	if !ok {
		message := "missing or wrong " + keyHeader
		if _, named := r.Header[http.CanonicalHeaderKey(tenantHeader)]; named {
			message = tenantHeader + " must be one owner/repo, with its own key in " + keyHeader
		}
		refuseUnread(w, r, "16", message, http.StatusUnauthorized)
		return nil
	}
	if tenant != legacyTenant && showsEveryTenant(r.URL.Path) {
		refuseUnread(w, r, "7", "this shows every tenant's calls, so it isn't for a tenant's key", http.StatusForbidden)
		return nil
	}
	return r.WithContext(withTenant(r.Context(), tenant))
}

// showsEveryTenant: the metrics and the records name clients, targets and threads of all tenants.
func showsEveryTenant(path string) bool {
	return path == "/metrics" || strings.HasPrefix(path, "/metrics/") || strings.HasPrefix(path, "/records")
}

// refuseUnread refuses a call whose body hasn't been read, without waiting for one that never ends.
func refuseUnread(w http.ResponseWriter, r *http.Request, code, message string, httpStatus int) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now())
	refuse(w, r, code, message, httpStatus)
}
