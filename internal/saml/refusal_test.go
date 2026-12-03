package saml

import (
	"fmt"
	"strings"
	"testing"

	crewjam "github.com/crewjam/saml"
)

func attribute(name, value string) string {
	return `<saml:Attribute Name="` + name + `"><saml:AttributeValue>` + value + `</saml:AttributeValue></saml:Attribute>`
}

func TestRolesComeFromSignedGroupsOnly(t *testing.T) {
	tests := []struct {
		name  string
		attrs string
		// old and new change the response after the IdP signed it.
		old, new  string
		wantAdmin bool
	}{
		{name: "member of the mapped group", attrs: attribute("groups", "dockmesh-admins"), wantAdmin: true},
		{name: "member of another group", attrs: attribute("groups", "staff")},
		{name: "group name in another attribute", attrs: attribute("displayName", "dockmesh-admins")},
		{name: "unsigned declaration renames the attribute", attrs: attribute("displayName", "dockmesh-admins"),
			old: `Name="displayName"`, new: `Name="displayName" xmlns:Name="groups"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newACSEnv(t)
			pending, body := e.signIn(t, assertionParts{issuer: true, subject: samlNameID, attrs: tt.attrs})
			changed := strings.Replace(body, tt.old, tt.new, 1)
			if tt.old != "" && changed == body {
				t.Fatal("response not changed")
			}
			res, err := e.post(pending, changed)
			if err != nil {
				t.Fatal(err)
			}
			var admin bool
			if err := e.s.db.QueryRow(`SELECT COUNT(*) > 0 FROM role_assignments WHERE user_id = ? AND role_name = 'admin'`,
				res.Login.User.ID).Scan(&admin); err != nil {
				t.Fatal(err)
			}
			if admin != tt.wantAdmin {
				t.Errorf("admin = %v, want %v", admin, tt.wantAdmin)
			}
		})
	}
}

func TestRefusedResponses(t *testing.T) {
	base := assertionParts{issuer: true, subject: samlNameID, attrs: attribute("groups", "staff")}
	with := func(change func(*assertionParts)) assertionParts {
		p := base
		change(&p)
		return p
	}
	tests := []struct {
		name       string
		parts      assertionParts
		change     func(string) string
		wantCode   string
		wantReason string
	}{
		{name: "no AuthnStatement", parts: with(func(p *assertionParts) { p.noAuthn = true }),
			wantCode: RefusedIncomplete, wantReason: "AuthnStatement"},
		{name: "unsigned assertion", parts: with(func(p *assertionParts) { p.unsigned = true }), wantCode: RefusedInvalid},
		{name: "group changed after signing", parts: base, wantCode: RefusedInvalid,
			change: func(s string) string { return strings.Replace(s, ">staff<", ">dockmesh-admins<", 1) }},
		{name: "ciphertext changed", parts: with(func(p *assertionParts) { p.encrypt = true }), wantCode: RefusedInvalid,
			change: func(s string) string {
				i := strings.LastIndex(s, "</xenc:CipherValue>") - 40
				c := byte('A')
				if s[i] == c {
					c = 'B'
				}
				return s[:i] + string(c) + s[i+1:]
			}},
		{name: "for another service", parts: with(func(p *assertionParts) { p.audience = "https://other.example" }),
			wantCode: RefusedSettings, wantReason: "AudienceRestriction"},
		{name: "larger than the limit", parts: base, wantCode: RefusedInvalid, wantReason: "too large",
			change: func(s string) string { return s + strings.Repeat(" ", maxACSBody) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newACSEnv(t)
			pending, body := e.signIn(t, tt.parts)
			if tt.change != nil {
				body = tt.change(body)
			}
			_, err := e.post(pending, body)
			if err == nil {
				t.Fatal("response accepted")
			}
			if code := RefusalCode(err); code != tt.wantCode {
				t.Errorf("code = %q, want %q (%s)", code, tt.wantCode, RefusalReason(err))
			}
			if reason := RefusalReason(err); !strings.Contains(reason, tt.wantReason) {
				t.Errorf("reason = %q, want it to mention %q", reason, tt.wantReason)
			}
		})
	}
}

func TestResponseIsAcceptedOnce(t *testing.T) {
	e := newACSEnv(t)
	pending, body := e.signIn(t, assertionParts{issuer: true, subject: samlNameID})
	if _, err := e.post(pending, body); err != nil {
		t.Fatal(err)
	}
	_, err := e.post(pending, body)
	if code := RefusalCode(err); code != RefusedUsed {
		t.Fatalf("second use: code = %q, err = %v; want %q", code, err, RefusedUsed)
	}
}

func TestSignInRekeysAMarkedAccount(t *testing.T) {
	e := newACSEnv(t)
	if _, err := e.s.db.Exec(`INSERT INTO users (id, username, email, password, saml_provider, saml_subject, saml_rekey_until)
		VALUES ('u1', 'ann', 'ann@example.com', 'x', 'corp', 'G-old', datetime('now','+30 days'))`); err != nil {
		t.Fatal(err)
	}
	for _, wantRekeyed := range []string{"u1", ""} {
		pending, body := e.signIn(t, assertionParts{issuer: true, subject: samlNameID})
		res, err := e.post(pending, body)
		if err != nil {
			t.Fatal(err)
		}
		if res.RekeyedUser != wantRekeyed || res.Login.User.ID != "u1" {
			t.Errorf("rekeyed %q, signed in %q; want %q, u1", res.RekeyedUser, res.Login.User.ID, wantRekeyed)
		}
	}
}

func TestRefusalCode(t *testing.T) {
	refused := func(private error) error {
		return fmt.Errorf("%w: %w", ErrInvalidAssertion, &crewjam.InvalidResponseError{PrivateErr: private})
	}
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"expired", refused(crewjam.ErrExpired), RefusedTime},
		{"IdP status", refused(crewjam.ErrBadStatus{Status: "urn:oasis:names:tc:SAML:2.0:status:Responder"}), RefusedByIdP},
		{"request ID", refused(crewjam.ErrRequestIDMismatch), RefusedUsed},
		{"decryption", refused(crewjam.ErrDecryptionFailed), RefusedInvalid},
		{"signature", refused(crewjam.ErrInvalidSignature), RefusedInvalid},
		{"parser panic", ErrLoginFailed, RefusedInvalid},
		{"missing email", ErrEmailRequired, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RefusalCode(tt.err); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
