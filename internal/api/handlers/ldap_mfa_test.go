package handlers

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ber "github.com/go-asn1-ber/asn1-ber"
	"github.com/go-ldap/ldap/v3"
	"github.com/pquerna/otp/totp"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/auth"
	"github.com/dockmesh/dockmesh/internal/ldapauth"
)

// serveDirectory answers binds and searches for the one entry "ann", whose
// password is testPassword, and returns its port.
func serveDirectory(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go serveDirectoryConn(conn)
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

func serveDirectoryConn(conn net.Conn) {
	defer conn.Close()
	str := func(tag ber.Tag, v string) *ber.Packet {
		return ber.NewString(ber.ClassUniversal, ber.TypePrimitive, tag, v, "")
	}
	send := func(id any, op *ber.Packet) {
		p := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "")
		p.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, id, ""))
		p.AppendChild(op)
		_, _ = conn.Write(p.Bytes())
	}
	result := func(op ber.Tag, code uint16) *ber.Packet {
		p := ber.Encode(ber.ClassApplication, ber.TypeConstructed, op, nil, "")
		p.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, uint64(code), ""))
		p.AppendChild(str(ber.TagOctetString, ""))
		p.AppendChild(str(ber.TagOctetString, ""))
		return p
	}
	for {
		req, err := ber.ReadPacket(conn)
		if err != nil || len(req.Children) < 2 {
			return
		}
		id, op := req.Children[0].Value, req.Children[1]
		switch op.Tag {
		case ldap.ApplicationBindRequest:
			code := uint16(ldap.LDAPResultInvalidCredentials)
			if op.Children[2].Data.String() == testPassword {
				code = ldap.LDAPResultSuccess
			}
			send(id, result(ldap.ApplicationBindResponse, code))
		case ldap.ApplicationSearchRequest:
			entry := ber.Encode(ber.ClassApplication, ber.TypeConstructed, ldap.ApplicationSearchResultEntry, nil, "")
			entry.AppendChild(str(ber.TagOctetString, "uid=ann,dc=example"))
			attrs := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "")
			for _, kv := range [][2]string{{"uid", "ann"}, {"mail", "ann@example.com"}, {"entryUUID", "5a1b6c2e-0000-1000-8000-00aabbccddee"}} {
				attr := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "")
				attr.AppendChild(str(ber.TagOctetString, kv[0]))
				vals := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSet, nil, "")
				vals.AppendChild(str(ber.TagOctetString, kv[1]))
				attr.AppendChild(vals)
				attrs.AppendChild(attr)
			}
			entry.AppendChild(attrs)
			send(id, entry)
			send(id, result(ldap.ApplicationSearchResultDone, ldap.LDAPResultSuccess))
		default:
			return
		}
	}
}

func newDirectoryEnv(t *testing.T, lockoutMax int) *authzEnv {
	t.Helper()
	e := newLoginEnv(t, lockoutMax)
	e.h.LDAP = ldapauth.NewService(e.db, e.h.Auth, nil)
	e.h.ldapLimits = newAuthLimits(loginIPMax, 10, loginIPWindow)
	if _, err := e.h.LDAP.CreateProvider(context.Background(), ldapauth.ProviderInput{
		Slug: "lab", DisplayName: "Lab", Host: "127.0.0.1", Port: serveDirectory(t), TLSMode: "none",
		UserSearchBase: "dc=example", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	e.router.Post("/auth/ldap/{slug}/login", e.h.LDAPLogin)
	return e
}

func directoryLogin(t *testing.T, e *authzEnv, password string) (int, auth.LoginResult) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"username": "ann", "password": password})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth/ldap/lab/login", strings.NewReader(string(body))))
	var res auth.LoginResult
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, res
}

// The directory checks only a password, so a user who set up a second
// factor in Dockmesh is asked for it, like after a local password.
func TestLDAPLoginAsksForSecondFactor(t *testing.T) {
	e := newDirectoryEnv(t, 0)
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := e.db.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	sessions := func() int { return count(`SELECT COUNT(*) FROM sessions`) }

	code, first := directoryLogin(t, e, testPassword)
	if code != http.StatusOK || first.MFARequired || first.AccessToken == "" || first.User == nil {
		t.Fatalf("without a second factor: %d %+v, want a session", code, first)
	}
	id := first.User.ID
	if n := count(`SELECT COUNT(*) FROM audit_log WHERE action = 'auth.sso_login'`); n != 1 {
		t.Errorf("auth.sso_login entries = %d, want 1", n)
	}

	secret := enrollTOTP(t, e, id)
	before := sessions()
	code, res := directoryLogin(t, e, testPassword)
	if code != http.StatusOK || !res.MFARequired || res.MFAToken == "" || res.AccessToken != "" || res.RefreshToken != "" || res.User != nil {
		t.Fatalf("with a second factor: %d %+v, want only a challenge", code, res)
	}
	if n := sessions(); n != before {
		t.Errorf("the password alone started a session (%d, before %d)", n, before)
	}
	if n := count(`SELECT COUNT(*) FROM audit_log WHERE action = 'auth.sso_login'`); n != 1 {
		t.Errorf("the password alone was audited as a sign-in (%d entries)", n)
	}
	if rr := e.do(http.MethodGet, "/me", res.MFAToken, nil); rr.Code != http.StatusUnauthorized {
		t.Errorf("challenge token as access token: %d, want 401", rr.Code)
	}
	if code, wrong := directoryLogin(t, e, "wrong"); code != http.StatusUnauthorized || wrong.MFARequired {
		t.Errorf("wrong password: %d %+v, want 401", code, wrong)
	}
	if rr := mfaAs(t, e, remoteN(1), res.MFAToken, "000000"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("wrong code: %d %s", rr.Code, rr.Body)
	}
	if got := failedAttempts(t, e, id); got != 1 {
		t.Errorf("failed_login_attempts = %d, want 1", got)
	}
	totpCode, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rr := mfaAs(t, e, remoteN(2), res.MFAToken, totpCode)
	var done auth.LoginResult
	if err := json.Unmarshal(rr.Body.Bytes(), &done); err != nil || rr.Code != http.StatusOK || done.AccessToken == "" {
		t.Fatalf("right code: %d %s", rr.Code, rr.Body)
	}
	if n := count(`SELECT COUNT(*) FROM audit_log WHERE action = ? AND details LIKE '%"mfa":"true"%'`, audit.ActionLogin); n != 1 {
		t.Errorf("audited sign-ins with a second factor = %d, want 1", n)
	}

	e.user("root", "admin")
	if rr := e.do(http.MethodDelete, "/users/"+id+"/mfa", e.login("root").AccessToken, nil); rr.Code != http.StatusNoContent {
		t.Fatalf("reset by an admin: %d %s", rr.Code, rr.Body)
	}
	if code, res := directoryLogin(t, e, testPassword); code != http.StatusOK || res.MFARequired || res.AccessToken == "" {
		t.Errorf("after the reset: %d %+v, want a session", code, res)
	}
}

func TestLDAPSecondFactorRecoveryCodeAndLockout(t *testing.T) {
	const lockout = 3
	e := newDirectoryEnv(t, lockout)
	ctx := context.Background()
	_, first := directoryLogin(t, e, testPassword)
	enr, err := e.h.Auth.StartTOTPEnrollment(ctx, first.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	code, err := totp.GenerateCode(enr.Secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := e.h.Auth.VerifyTOTPEnrollment(ctx, first.User.ID, code)
	if err != nil {
		t.Fatal(err)
	}

	_, res := directoryLogin(t, e, testPassword)
	if rr := mfaAs(t, e, remoteN(0), res.MFAToken, recovery[0]); rr.Code != http.StatusOK {
		t.Fatalf("recovery code: %d %s", rr.Code, rr.Body)
	}
	if rr := mfaAs(t, e, remoteN(1), res.MFAToken, recovery[0]); rr.Code != http.StatusUnauthorized {
		t.Fatalf("used recovery code: %d, want 401", rr.Code)
	}
	for i := range lockout - 1 {
		// A right password in between must not clear the wrong codes.
		_, res = directoryLogin(t, e, testPassword)
		if rr := mfaAs(t, e, remoteN(i+2), res.MFAToken, "000000"); rr.Code != http.StatusUnauthorized {
			t.Fatalf("wrong code: %d %s", rr.Code, rr.Body)
		}
	}
	_, res = directoryLogin(t, e, testPassword)
	if rr := mfaAs(t, e, remoteN(9), res.MFAToken, recovery[1]); rr.Code != http.StatusLocked {
		t.Fatalf("right code on the locked account: %d %s, want 423", rr.Code, rr.Body)
	}
}
