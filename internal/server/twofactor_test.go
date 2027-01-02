package server

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The test vectors of RFC 6238, their last six digits.
func TestTOTPVectors(t *testing.T) {
	t.Parallel()
	secret := b32.EncodeToString([]byte("12345678901234567890"))
	for at, want := range map[int64]string{59: "287082", 1111111109: "081804", 1111111111: "050471", 1234567890: "005924", 2000000000: "279037", 20000000000: "353130"} {
		now := time.Unix(at, 0)
		if got := totpCode(secret, totpStep(now)); got != want {
			t.Errorf("at %d: %s, want %s", at, got, want)
		}
		if matchTOTP(secret, want, now.Add(totpPeriod*time.Second)) != totpStep(now) {
			t.Errorf("at %d: the code before isn't accepted", at)
		}
		if matchTOTP(secret, want, now.Add(2*totpPeriod*time.Second)) != 0 {
			t.Errorf("at %d: an old code is accepted", at)
		}
	}
	if matchTOTP("", "000000", time.Now()) != 0 || matchTOTP(secret, "", time.Now()) != 0 {
		t.Error("nothing matched something")
	}
}

var (
	secretRE   = regexp.MustCompile(`<pre class="copy">((?:[A-Z2-7]{4} ?){8})</pre>`)
	recoveryRE = regexp.MustCompile(`[A-Z2-7]{5}-[A-Z2-7]{5}`)
)

// turnOn sets two-factor sign-in up in the browser c.
func (h *harness) turnOn(c *http.Client, pw string) (secret string, recovery []string) {
	h.t.Helper()
	_, b := h.post(c, "/account/two-factor/start", url.Values{"current": {pw}})
	m := secretRE.FindStringSubmatch(b)
	if m == nil || !strings.Contains(b, `src="data:image/png;base64,`) {
		h.t.Fatalf("no secret or QR code:\n%s", b)
	}
	secret = strings.ReplaceAll(m[1], " ", "")
	_, b = h.post(c, "/account/two-factor/confirm", url.Values{"code": {totpCode(secret, totpStep(time.Now()))}})
	if recovery = recoveryRE.FindAllString(b, -1); len(recovery) != recoveryCodes {
		h.t.Fatalf("%d recovery codes:\n%s", len(recovery), b)
	}
	return secret, recovery
}

// fresh forgets the last code used, as if time had passed.
func (h *harness) fresh() { h.srv.DB.Exec(`UPDATE user_totp SET last_step = 0`) }

func (h *harness) signedIn(c *http.Client) bool {
	code, _ := h.status(c, "/account")
	return code == http.StatusOK
}

func TestTwoFactorSignIn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	id := h.addUser("fay", RoleMember)
	web, other := h.loginAs("fay", memberPW), h.loginAs("fay", memberPW)

	if _, b := h.post(web, "/account/two-factor/start", url.Values{"current": {"wrong"}}); secretRE.MatchString(b) {
		t.Error("set up without the password")
	}
	// Set up but not confirmed: signing in is as before.
	h.post(web, "/account/two-factor/start", url.Values{"current": {memberPW}})
	if !h.signedIn(h.loginAs("fay", memberPW)) {
		t.Error("an unconfirmed setup already asks for a code")
	}
	if _, b := h.post(web, "/account/two-factor/confirm", url.Values{"code": {"12345"}}); !strings.Contains(b, "isn&#39;t right") {
		t.Error("wrong first code not refused")
	}
	secret, recovery := h.turnOn(web, memberPW)
	if !h.signedIn(web) || h.signedIn(other) {
		t.Error("want this browser signed in and the other one out")
	}
	now := func() url.Values {
		return url.Values{"code": {totpCode(secret, totpStep(time.Now()))}, "next": {"/devices"}}
	}

	// The password alone isn't enough.
	c := h.loginAs("fay", memberPW)
	if h.signedIn(c) {
		t.Fatal("signed in without a code")
	}
	// The code that turned it on was used up by that.
	h.srv.DB.Exec(`UPDATE user_totp SET last_step = ?`, totpStep(time.Now())+1)
	if h.post(c, "/login/code", now()); h.signedIn(c) {
		t.Fatal("a used code works again")
	}
	h.fresh()
	if code, _ := h.post(c, "/login/code", now()); code != http.StatusSeeOther || !h.signedIn(c) {
		t.Fatalf("right code refused: %d", code)
	}
	// Without the cookie from the password step, a code does nothing.
	h.fresh()
	if c := (&http.Client{}); true {
		if _, b := h.post(c, "/login/code", now()); !strings.Contains(b, "Sign in again") {
			t.Error("code accepted without a password")
		}
	}

	// A recovery code works once, typed any way.
	c = h.loginAs("fay", memberPW)
	rc := url.Values{"code": {strings.ToLower(strings.ReplaceAll(recovery[0], "-", " "))}}
	if h.post(c, "/login/code", rc); !h.signedIn(c) {
		t.Error("recovery code refused")
	}
	c = h.loginAs("fay", memberPW)
	if h.post(c, "/login/code", rc); h.signedIn(c) {
		t.Error("recovery code worked twice")
	}

	// A reset link replaces the password, not the code.
	h.fresh()
	path, err := newUserLink(context.Background(), h.srv.DB, id, "reset", 1)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := h.status(c, "/login/code"); code != http.StatusSeeOther {
		t.Error("a sign-in begun with the old password can go on")
	}
	const pw2 = "another horse battery staple"
	h.post(c, path, url.Values{"password": {pw2}, "again": {pw2}})
	if h.signedIn(c) {
		t.Error("a reset link signs in without a code")
	}
	if h.post(c, "/login/code", now()); !h.signedIn(c) {
		t.Error("can't go on with a code after a reset link")
	}

	if h.post(c, "/account/two-factor/off", url.Values{"current": {"wrong"}}); h.count(`SELECT COUNT(*) FROM user_totp`) != 1 {
		t.Error("turned off without the password")
	}
	h.post(c, "/account/two-factor/off", url.Values{"current": {pw2}})
	if h.count(`SELECT COUNT(*) FROM user_totp`)+h.count(`SELECT COUNT(*) FROM user_recovery_codes`) != 0 || !h.signedIn(h.loginAs("fay", pw2)) {
		t.Error("not turned off")
	}
}

func TestTwoFactorGuessing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.addUser("gil", RoleMember)
	secret, recovery := h.turnOn(h.loginAs("gil", memberPW), memberPW)
	h.fresh()
	bad := "000000"
	for matchTOTP(secret, bad, time.Now()) != 0 || matchTOTP(secret, bad, time.Now().Add(time.Minute)) != 0 {
		bad = "0" + bad[:4] + "1"
	}
	c := h.loginAs("gil", memberPW)
	for range freePerUser + 1 {
		h.post(c, "/login/code", url.Values{"code": {bad}})
	}
	// Signing in with the password again doesn't start the count over, and
	// it holds for recovery codes too.
	c = h.loginAs("gil", memberPW)
	for _, code := range []string{totpCode(secret, totpStep(time.Now())), recovery[0]} {
		if _, b := h.post(c, "/login/code", url.Values{"code": {code}}); h.signedIn(c) || !strings.Contains(b, "Too many attempts") {
			t.Error("guessing isn't held back")
		}
	}
}

func TestTwoFactorRequired(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	id := h.addUser("hal", RoleMember)
	admin, hal := h.loginAs("admin", "pw"), h.loginAs("hal", memberPW)
	tok := h.readToken(id)
	if h.post(hal, "/settings", url.Values{"require_two_factor": {"1"}}); h.srv.twoFactorRequired(context.Background()) {
		t.Fatal("a member made it required")
	}
	h.post(admin, "/settings", url.Values{"require_two_factor": {"1"}})
	if h.count(`SELECT COUNT(*) FROM audit_log WHERE action = 'settings.two-factor'`) != 1 {
		t.Error("not in the audit log")
	}
	for name, c := range map[string]*http.Client{"signed in before": hal, "signing in now": h.loginAs("hal", memberPW), "the admin": admin} {
		for _, p := range []string{"/", "/account", "/devices"} {
			if code, _ := h.status(c, p); code != http.StatusSeeOther {
				t.Errorf("%s: %s is %d without two-factor", name, p, code)
			}
		}
		if code, _ := h.status(c, "/api/v1/repos"); code != http.StatusForbidden {
			t.Errorf("%s: the API is %d without two-factor", name, code)
		}
		if code, _ := h.post(c, "/devices/enroll-code", nil); code != http.StatusSeeOther {
			t.Errorf("%s: could post without two-factor: %d", name, code)
		}
		if code, _ := h.status(c, "/account/two-factor"); code != http.StatusOK {
			t.Errorf("%s: can't set it up: %d", name, code)
		}
	}
	h.turnOn(hal, memberPW)
	if code, _ := h.status(hal, "/"); code != http.StatusOK {
		t.Errorf("still held back after setting it up: %d", code)
	}
	req, _ := http.NewRequest("GET", h.http.URL+"/api/v1/repos", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusOK {
		t.Errorf("API token: %v %v", resp, err)
	}
	// With a temporary password, that comes first.
	h.srv.DB.Exec(`UPDATE users SET must_change_password = 1 WHERE id = 1`)
	if code, _ := h.status(admin, "/account"); code != http.StatusOK {
		t.Errorf("can't change a temporary password: %d", code)
	}
}

func TestTwoFactorReset(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ida := h.addUser("ida", RoleMember)
	admin, web := h.loginAs("admin", "pw"), h.loginAs("ida", memberPW)
	reset := "/admin/users/" + itoa(ida) + "/two-factor/reset"
	h.turnOn(web, memberPW)
	if code, _ := h.post(web, reset, nil); code != http.StatusNotFound {
		t.Errorf("a member can post the reset: %d", code)
	}
	h.post(admin, reset, nil)
	if h.signedIn(web) || !h.signedIn(h.loginAs("ida", memberPW)) {
		t.Error("want her signed out, and able to sign in with the password alone")
	}
	h.turnOn(h.loginAs("ida", memberPW), memberPW)
	var out bytes.Buffer
	if err := AdminCommand(context.Background(), h.srv.DB, []string{"reset-two-factor", "ida"}, &out); err != nil {
		t.Fatal(err)
	}
	if !h.signedIn(h.loginAs("ida", memberPW)) {
		t.Error("the command line didn't reset it")
	}
	if n := h.count(`SELECT COUNT(*) FROM audit_log WHERE action = 'two-factor.reset' AND target = 'ida'`); n != 2 {
		t.Errorf("%d resets in the audit log", n)
	}
}
