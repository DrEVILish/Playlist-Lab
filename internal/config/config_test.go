package config

import "testing"

// Config precedence is env var > persisted DB override > hardcoded
// default; this package only handles the env-var/default half (the DB
// override layer lives elsewhere), so these tests pin getEnv/getBool's own
// contract: an explicit env var always wins, and a missing or garbage value
// always falls back to the caller's default rather than zero-valuing it.
func TestGetEnv_OverridesDefault(t *testing.T) {
	t.Setenv("PLL_TEST_STR", "explicit")
	if got := getEnv("PLL_TEST_STR", "fallback"); got != "explicit" {
		t.Fatalf("getEnv with a set var: got %q, want %q", got, "explicit")
	}
}

func TestGetEnv_FallsBackWhenUnset(t *testing.T) {
	if got := getEnv("PLL_TEST_UNSET_STR", "fallback"); got != "fallback" {
		t.Fatalf("getEnv with no var: got %q, want %q", got, "fallback")
	}
}

func TestGetBool_ParsesExplicitValues(t *testing.T) {
	cases := map[string]bool{"true": true, "false": false, "1": true, "0": false, "TRUE": true}
	for raw, want := range cases {
		t.Setenv("PLL_TEST_BOOL", raw)
		if got := getBool("PLL_TEST_BOOL", !want); got != want {
			t.Errorf("getBool(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestGetBool_FallsBackWhenUnset(t *testing.T) {
	if got := getBool("PLL_TEST_BOOL_UNSET", true); got != true {
		t.Fatalf("getBool with no var: got %v, want true", got)
	}
	if got := getBool("PLL_TEST_BOOL_UNSET", false); got != false {
		t.Fatalf("getBool with no var: got %v, want false", got)
	}
}

// The bug this guards against: strconv.ParseBool errors on anything outside
// its known token set (true/false/1/0/t/f/...), and an unchecked error would
// zero-value the result to false regardless of the caller's requested
// default - silently flipping an "enabled by default" feature off for any
// admin who sets ENABLE_JOBS=yes instead of ENABLE_JOBS=true.
func TestGetBool_GarbageValueFallsBackToDefault(t *testing.T) {
	t.Setenv("PLL_TEST_BOOL_GARBAGE", "yes")
	if got := getBool("PLL_TEST_BOOL_GARBAGE", true); got != true {
		t.Errorf("garbage value with default=true: got %v, want true", got)
	}
	if got := getBool("PLL_TEST_BOOL_GARBAGE", false); got != false {
		t.Errorf("garbage value with default=false: got %v, want false", got)
	}
}

// cmd/server/main.go refuses to boot in production when this reports true, so
// a wrong answer either bricks a correctly-configured deploy or lets an
// unconfigured one serve with a key published in this repo.
func TestUsingDefaultSessionSecret(t *testing.T) {
	for _, value := range []string{"", "   ", "change-this-to-a-random-string-in-production"} {
		if !(Config{SessionSecret: value}).UsingDefaultSessionSecret() {
			t.Errorf("production guard accepted empty or sample key %q", value)
		}
	}
	if got := (Config{SessionSecret: defaultSessionSecret}).UsingDefaultSessionSecret(); !got {
		t.Errorf("with the fallback value: got %v, want true", got)
	}
	if got := (Config{SessionSecret: "a-real-secret"}).UsingDefaultSessionSecret(); got {
		t.Errorf("with a real secret: got %v, want false", got)
	}
	t.Setenv("SESSION_SECRET", "from-the-environment")
	if got := Load().UsingDefaultSessionSecret(); got {
		t.Errorf("with SESSION_SECRET set: got %v, want false", got)
	}
}

func TestCookieSecureDefaultsToProduction(t *testing.T) {
	t.Setenv("COOKIE_SECURE", "")
	t.Setenv("NODE_ENV", "production")
	if !Load().CookieSecure {
		t.Fatalf("CookieSecure in production with COOKIE_SECURE unset = false, want true")
	}

	t.Setenv("COOKIE_SECURE", "false")
	if Load().CookieSecure {
		t.Fatalf("CookieSecure with explicit COOKIE_SECURE=false = true, want false")
	}

	t.Setenv("COOKIE_SECURE", "")
	t.Setenv("NODE_ENV", "development")
	if Load().CookieSecure {
		t.Fatalf("CookieSecure in development with COOKIE_SECURE unset = true, want false")
	}
}

func TestParseTrustedProxies(t *testing.T) {
	if got := parseTrustedProxies(""); len(got) != 0 {
		t.Fatalf("empty = %v, want nil", got)
	}
	if got := parseTrustedProxies("false"); len(got) != 0 {
		t.Fatalf("false = %v, want nil", got)
	}
	if got := parseTrustedProxies("true"); len(got) != 2 || got[0].String() != "127.0.0.1/32" || got[1].String() != "::1/128" {
		t.Fatalf("true = %v, want loopback prefixes", got)
	}
	got := parseTrustedProxies("192.168.10.120, 10.0.0.0/24, ::1, not-an-ip")
	want := []string{"192.168.10.120/32", "10.0.0.0/24", "::1/128"}
	if len(got) != len(want) {
		t.Fatalf("len = %d (%v), want %v", len(got), got, want)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Errorf("got[%d] = %q, want %q", i, got[i].String(), want[i])
		}
	}
}
