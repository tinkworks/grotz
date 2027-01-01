package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	testKey  = "the-old-shared-key-of-32-characters"
	testRoot = "0123456789abcdef0123456789abcdef"
)

// testTenants reads them from the environment, as the proxy does.
func testTenants(t *testing.T, root, revoked string) *tenants {
	t.Helper()
	t.Setenv("GROTZ_KEY", testKey)
	t.Setenv(rootEnv, root)
	t.Setenv(revokedEnv, revoked)
	who, err := readTenants()
	if err != nil {
		t.Fatal(err)
	}
	return who
}

// The expected keys are from openssl: printf %s MESSAGE | openssl dgst -sha256 -hmac ROOT
func TestDeriveKey(t *testing.T) {
	for generation, want := range map[int64]string{
		0:  "36d8023e8df39037fdf13635ce8158f7499cf6d8451cc7861682da8daf302eb4",
		1:  "342f69c542049a4b57e65125da9579a7f318e43770730ea86f4c2a072d2704d8",
		12: "68e257427cc317a38068d7d5f1551f8c8abeadf285334d54d06159ac9d69d576",
	} {
		if got := deriveKey([]byte(testRoot), "tinkworks/grotz", generation); got != want {
			t.Errorf("generation %d: %s", generation, got)
		}
	}
}

func TestValidTenant(t *testing.T) {
	for _, name := range []string{"a/b", "tinkworks/rust-build", "A.b_c-1/2.x", "a/" + strings.Repeat("b", 198)} {
		if !validTenant(name) {
			t.Errorf("%q is refused", name)
		}
	}
	for _, name := range []string{
		"", "/", "a", "a/", "/b", "a/b/c", "a//b", " a/b", "a/b ", "a/b\n", "a/b#1", "a/b=1", "a/b,c/d", "a/b\x00", "a/ü",
		legacyTenant, "a/" + strings.Repeat("b", 199),
	} {
		if validTenant(name) {
			t.Errorf("%q is taken", name)
		}
	}
}

func TestReadTenantsRefusesWhatItCannotTrust(t *testing.T) {
	for _, c := range []struct{ key, root, revoked string }{
		{"", testRoot, ""},
		{"short", testRoot, ""},
		{testKey, "short", ""},
		{testKey, testRoot + " ", ""},
		{testKey, "\n" + testRoot, ""},
		{testKey, testKey, ""},
		{testKey, testRoot, " "},
		{testKey, testRoot, ","},
		{testKey, testRoot, "a/b,"},
		{testKey, testRoot, ",a/b"},
		{testKey, testRoot, "a/b, c/d"},
		{testKey, testRoot, "a"},
		{testKey, testRoot, "a/b="},
		{testKey, testRoot, "a/b=-1"},
		{testKey, testRoot, "a/b=+1"},
		{testKey, testRoot, "a/b=01"},
		{testKey, testRoot, "a/b=1 "},
		{testKey, testRoot, "a/b=1=2"},
		{testKey, testRoot, "a/b=99999999999"},
		{testKey, testRoot, "a/b,a/b=1"},
		{testKey, testRoot, "a/b\nc/d"},
		{testKey, "", "a"}, // also without tenants
	} {
		t.Setenv("GROTZ_KEY", c.key)
		t.Setenv(rootEnv, c.root)
		t.Setenv(revokedEnv, c.revoked)
		_, err := readTenants()
		if err == nil {
			t.Errorf("%+v is taken", c)
		} else if c.root != "" && strings.Contains(err.Error(), c.root) {
			t.Errorf("the error shows the root: %v", err)
		}
	}
}

func TestAuthenticate(t *testing.T) {
	key := func(tenant string, generation int64) string {
		return deriveKey([]byte(testRoot), tenant, generation)
	}
	one := []string{"acme/one"}
	for name, c := range map[string]struct {
		tenants, keys []string
		want          string // empty: refused
	}{
		"legacy":                         {nil, []string{testKey}, legacyTenant},
		"legacy without a key":           {nil, nil, ""},
		"legacy with a wrong key":        {nil, []string{testKey + "x"}, ""},
		"a tenant's key without a name":  {nil, []string{key("acme/one", 0)}, ""},
		"the root as a key":              {nil, []string{testRoot}, ""},
		"a tenant":                       {one, []string{key("acme/one", 0)}, "acme/one"},
		"no key":                         {one, nil, ""},
		"an empty key":                   {one, []string{""}, ""},
		"the legacy key with a name":     {one, []string{testKey}, ""},
		"the root with a name":           {one, []string{testRoot}, ""},
		"another tenant's key":           {one, []string{key("acme/two", 0)}, ""},
		"an upper-case key":              {one, []string{strings.ToUpper(key("acme/one", 0))}, ""},
		"another spelling of the name":   {[]string{"Acme/one"}, []string{key("acme/one", 0)}, ""},
		"another generation":             {one, []string{key("acme/one", 1)}, ""},
		"two names":                      {[]string{"acme/one", "acme/two"}, []string{key("acme/one", 0)}, ""},
		"two keys":                       {one, []string{key("acme/one", 0), key("acme/one", 0)}, ""},
		"an empty name, legacy key":      {[]string{""}, []string{testKey}, ""},
		"the name legacy":                {[]string{legacyTenant}, []string{testKey}, ""},
		"an invalid name, its key":       {[]string{"acme"}, []string{key("acme", 0)}, ""},
		"a name that is a generation":    {[]string{"acme/one#1"}, []string{key("acme/one", 1)}, ""},
		"revoked":                        {[]string{"acme/gone"}, []string{key("acme/gone", 0)}, ""},
		"revoked, generation 1":          {[]string{"acme/gone"}, []string{key("acme/gone", 1)}, ""},
		"rotated, the old key":           {[]string{"acme/new"}, []string{key("acme/new", 0)}, ""},
		"rotated, one generation behind": {[]string{"acme/new"}, []string{key("acme/new", 1)}, ""},
		"rotated, the new key":           {[]string{"acme/new"}, []string{key("acme/new", 2)}, "acme/new"},
		"generation 0 by name":           {[]string{"acme/zero"}, []string{key("acme/zero", 0)}, "acme/zero"},
	} {
		who := testTenants(t, testRoot, "acme/gone,acme/new=2,acme/zero=0")
		r := httptest.NewRequest("POST", "/a.B/C", nil)
		if c.tenants != nil {
			r.Header["X-Grotz-Tenant"] = c.tenants
		}
		if c.keys != nil {
			r.Header["X-Grotz-Key"] = c.keys
		}
		w := httptest.NewRecorder()
		got := who.admit(w, r)
		switch {
		case c.want == "" && got != nil:
			t.Errorf("%s: let in as %s", name, tenantOf(got.Context()))
		case c.want == "" && w.Code != http.StatusUnauthorized:
			t.Errorf("%s: status %d", name, w.Code)
		case c.want != "" && got == nil:
			t.Errorf("%s: refused", name)
		case c.want != "" && tenantOf(got.Context()) != c.want:
			t.Errorf("%s: taken for %s", name, tenantOf(got.Context()))
		}
	}
}

// Without GROTZ_ROOT the shared key works as before, and nothing else does.
func TestNoRootNoTenants(t *testing.T) {
	who := testTenants(t, "", "")
	for _, c := range []struct {
		tenant, key string
		ok          bool
	}{
		{"", testKey, true},
		{"", "", false},
		{"acme/one", testKey, false},
		{"acme/one", deriveKey(nil, "acme/one", 0), false},
	} {
		r := httptest.NewRequest("POST", "/a.B/C", nil)
		r.Header.Set(keyHeader, c.key)
		if c.tenant != "" {
			r.Header.Set(tenantHeader, c.tenant)
		}
		if got := who.admit(httptest.NewRecorder(), r) != nil; got != c.ok {
			t.Errorf("tenant %q, key %q: got %v", c.tenant, c.key, got)
		}
	}
}

func TestOnlyLegacySeesMetricsAndRecords(t *testing.T) {
	who := testTenants(t, testRoot, "")
	for _, path := range []string{"/metrics", "/metrics/worker", "/metrics/proxy", "/records", "/records/threads"} {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set(tenantHeader, "acme/one")
		r.Header.Set(keyHeader, deriveKey([]byte(testRoot), "acme/one", 0))
		w := httptest.NewRecorder()
		if who.admit(w, r) != nil || w.Code != http.StatusForbidden {
			t.Errorf("%s for a tenant: status %d", path, w.Code)
		}
		r.Header.Set("Content-Type", "application/grpc")
		w = httptest.NewRecorder()
		if who.admit(w, r) != nil || w.Header().Get("grpc-status") != "7" {
			t.Errorf("%s for a tenant with gRPC: %v", path, w.Header())
		}
		r = httptest.NewRequest("GET", path, nil)
		r.Header.Set(keyHeader, testKey)
		if who.admit(httptest.NewRecorder(), r) == nil {
			t.Errorf("%s is refused to the shared key", path)
		}
	}
}
