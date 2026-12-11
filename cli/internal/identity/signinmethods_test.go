package identity

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/altlimit/altengine/cli/internal/control"
)

// Password on/off, magic link and the sign-up email-domain limit, as hosted.

func TestPasswordOffSignupEmailsACodeInstead(t *testing.T) {
	srv, reg := newTestServer(t)
	base := srv.URL + "/v1/auth/app"
	reg.SetConfig(reg.GetOrCreate("auth", "app"), map[string]any{"passwordEnabled": false, "passwordlessEnabled": true})

	if status, cfg := do(t, "GET", base+"/config", "", ""); status != 200 || cfg["methods"].(map[string]any)["password"] != false {
		t.Fatalf("config -> %d %v", status, cfg)
	}
	if status, out := do(t, "POST", base+"/signup", `{"email":"ann@example.com","password":"hunter2hunter"}`, ""); status != 400 {
		t.Fatalf("a password at sign-up with passwords off -> %d %v", status, out)
	}
	status, out := do(t, "POST", base+"/signup", `{"email":"ann@example.com"}`, "")
	if status != 201 || out["signin_code_sent"] != true || out["id_token"] != nil {
		t.Fatalf("signup -> %d %v", status, out)
	}
	code, _ := out["dev_code"].(string)
	status, in := do(t, "POST", base+"/passwordless/verify", `{"identifier":"ann@example.com","code":"`+code+`"}`, "")
	if status != 200 || in["id_token"] == nil {
		t.Fatalf("verify -> %d %v", status, in)
	}
	for _, path := range []string{"/signin", "/password/reset/start", "/password/reset/verify"} {
		if status, out := do(t, "POST", base+path, `{"identifier":"ann@example.com","password":"x","code":"1","new_password":"hunter2hunter"}`, ""); status != 403 {
			t.Fatalf("%s with passwords off -> %d %v", path, status, out)
		}
	}
}

func TestNoSignInMethodRefusesSignup(t *testing.T) {
	srv, reg := newTestServer(t)
	base := srv.URL + "/v1/auth/app"
	reg.SetConfig(reg.GetOrCreate("auth", "app"), map[string]any{"passwordEnabled": false})
	if status, out := do(t, "POST", base+"/signup", `{"email":"ann@example.com"}`, ""); status != 403 {
		t.Fatalf("signup with no method -> %d %v", status, out)
	}
}

func TestAccountWithoutPasswordRefusesPasswords(t *testing.T) {
	reg, _ := control.New("")
	svc := NewService(reg, NewManager(""), true)
	mux := http.NewServeMux()
	NewHandler(reg, svc).Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	base := srv.URL + "/v1/auth/app"
	inst := reg.GetOrCreate("auth", "app")
	cfg := ParseConfig(inst.Config())
	store, err := svc.Mgr.Open(inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AdminCreateUser(store, cfg, map[string]any{"email": "bo@example.com"}); err != nil {
		t.Fatal(err)
	}
	for _, pw := range []string{"", "x", "hunter2hunter"} {
		if status, out := do(t, "POST", base+"/signin", `{"identifier":"bo@example.com","password":"`+pw+`"}`, ""); status != 401 {
			t.Fatalf("password %q on an account with none -> %d %v", pw, status, out)
		}
	}
	if _, err := AdminCreateUser(store, cfg, map[string]any{"email": "cy@example.com", "password": "short"}); err == nil {
		t.Fatal("a short password must still be refused")
	}
}

func TestMagicLinkOnlyOpensPasswordless(t *testing.T) {
	srv, reg := newTestServer(t)
	base := srv.URL + "/v1/auth/app"
	reg.SetConfig(reg.GetOrCreate("auth", "app"), map[string]any{"magicLinkEnabled": true, "magicLinkUrl": "https://app.example.com/in"})
	do(t, "POST", base+"/signup", `{"email":"ann@example.com","password":"hunter2hunter"}`, "")
	status, start := do(t, "POST", base+"/passwordless/start", `{"identifier":"ann@example.com"}`, "")
	code, _ := start["dev_code"].(string)
	if status != 200 || code == "" {
		t.Fatalf("start with magic link only -> %d %v", status, start)
	}
	if status, in := do(t, "POST", base+"/passwordless/verify", `{"identifier":"ann@example.com","code":"`+code+`"}`, ""); status != 200 || in["id_token"] == nil {
		t.Fatalf("verify -> %d %v", status, in)
	}
	u, _ := url.Parse(MagicLink("https://app.example.com/in?x=1", "ann+1@example.com", "012345"))
	if u.Query().Get("x") != "1" || u.Query().Get("ae_code") != "012345" || u.Query().Get("ae_identifier") != "ann+1@example.com" {
		t.Fatalf("magic link = %s", u)
	}
}

func TestSignupEmailDomains(t *testing.T) {
	srv, reg := newTestServer(t)
	base := srv.URL + "/v1/auth/app"
	reg.SetConfig(reg.GetOrCreate("auth", "app"), map[string]any{"allowedEmailDomains": []any{"Example.com", "*.corp.example.org"}})
	for email, want := range map[string]int{
		"a@elsewhere.io":        403,
		"a@sub.example.com":     403,
		"a@corp.example.org":    403,
		"a@example.com":         201,
		"a@eu.corp.example.org": 201,
	} {
		status, out := do(t, "POST", base+"/signup", `{"email":"`+email+`","password":"hunter2hunter"}`, "")
		if status != want {
			t.Fatalf("%s -> %d %v, want %d", email, status, out, want)
		}
		if want == 403 && errCode(out) != "EMAIL_DOMAIN_NOT_ALLOWED" {
			t.Fatalf("%s -> %v", email, out)
		}
	}
}

func TestSignInMethodConfigChecks(t *testing.T) {
	username := map[string]any{"identityField": "username", "fields": []any{map[string]any{"key": "username", "type": "string", "required": true}}}
	for name, c := range map[string]struct {
		cfg  map[string]any
		want string
	}{
		"magic link without a page": {map[string]any{"magicLinkEnabled": true}, "magicLinkUrl is required"},
		"plain http page":           {map[string]any{"magicLinkEnabled": true, "magicLinkUrl": "http://app.example.com"}, "https"},
		"fragment":                  {map[string]any{"magicLinkEnabled": true, "magicLinkUrl": "https://app.example.com/#x"}, "fragment"},
		"not a domain":              {map[string]any{"allowedEmailDomains": []any{"localhost"}}, "not a domain"},
		"domains, no email":         {map[string]any{"allowedEmailDomains": []any{"example.com"}, "signup": username}, "allowedEmailDomains needs"},
		"magic link, no email":      {map[string]any{"magicLinkEnabled": true, "magicLinkUrl": "https://a.example.com", "signup": username}, "magic link sign-in needs"},
	} {
		err := ValidateConfig(c.cfg)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	if err := ValidateConfig(map[string]any{"magicLinkEnabled": true, "magicLinkUrl": "http://localhost:5173/in", "allowedEmailDomains": []any{"*.example.com"}, "passwordEnabled": false}); err != nil {
		t.Fatalf("a valid config was refused: %v", err)
	}
}
