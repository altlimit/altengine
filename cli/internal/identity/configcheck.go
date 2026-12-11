package identity

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/altlimit/altengine/cli/internal/common"
)

// ValidateConfig is the auth instance's config check on a write: the hosted rules a local config
// most often trips on. Settings may sit at the top level or under `settings`, as ParseConfig reads
// them.
func ValidateConfig(cfg map[string]any) error {
	return ValidateConfigChange(cfg, nil)
}

// ValidateConfigChange is ValidateConfig for a save that replaces `before`: a rule filter already
// stored there is grandfathered, as hosted (see ValidateAccessChange).
func ValidateConfigChange(cfg, before map[string]any) error {
	settings := cfg
	if s, ok := cfg["settings"].(map[string]any); ok {
		settings = s
	}
	if err := common.CheckRegion(settings); err != nil {
		return err
	}
	key, _ := lookup(cfg, "captchaSiteKey").(string)
	key = strings.TrimSpace(key)
	if len(key) > 200 {
		return common.BadRequest("captchaSiteKey is too long")
	}
	if on, _ := lookup(cfg, "captchaEnabled").(bool); on && key == "" {
		return common.BadRequest("captchaSiteKey is required when captcha is enabled")
	}
	if err := ValidateAccessChange(cfg["access"], before["access"]); err != nil {
		return err
	}
	if err := checkEmailDomains(lookup(cfg, "allowedEmailDomains")); err != nil {
		return err
	}
	parsed := ParseConfig(cfg)
	if err := checkMagicLinkURL(parsed.MagicLinkURL); err != nil {
		return err
	}
	if parsed.MagicLinkEnabled && parsed.MagicLinkURL == "" {
		return common.BadRequest("magicLinkUrl is required when magic link sign-in is enabled")
	}
	if parsed.RequireEmailVerification && !signupCanEmail(parsed.Signup) {
		return common.BadRequest("requireEmailVerification needs an email address to send to: make the identity field an email, or collect an 'email' field in the signup form")
	}
	if len(parsed.AllowedEmailDomains) > 0 && !signupCanEmail(parsed.Signup) {
		return common.BadRequest("allowedEmailDomains needs an email address to check: make the identity field an email, or collect an 'email' field in the signup form")
	}
	if parsed.MagicLinkEnabled && !signupCanEmail(parsed.Signup) {
		return common.BadRequest("magic link sign-in needs an email address to send to: make the identity field an email, or collect an 'email' field in the signup form")
	}
	return nil
}

const maxEmailDomains = 50

var domainRE = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

// normalizeDomain lowercases a domain entry and drops a leading "@".
func normalizeDomain(d string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(d)), "@")
}

// normalizeDomains is the stored form of the list: normalized and deduplicated.
func normalizeDomains(in []string) []string {
	out := []string{}
	for _, d := range in {
		n := normalizeDomain(d)
		dup := false
		for _, o := range out {
			dup = dup || o == n
		}
		if n != "" && !dup {
			out = append(out, n)
		}
	}
	return out
}

// checkEmailDomains is the hosted rule for allowedEmailDomains: up to 50 hostnames, each
// optionally "*." for any subdomain.
func checkEmailDomains(v any) error {
	if v == nil {
		return nil
	}
	list, ok := v.([]any)
	if !ok {
		return common.BadRequest("allowedEmailDomains must be an array of domains")
	}
	if len(list) > maxEmailDomains {
		return common.BadRequest(fmt.Sprintf("allowedEmailDomains may list at most %d domains", maxEmailDomains))
	}
	for _, raw := range list {
		s, ok := raw.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return common.BadRequest("each allowed email domain must be a non-empty string")
		}
		host := strings.TrimPrefix(normalizeDomain(s), "*.")
		if len(host) > 253 || !domainRE.MatchString(host) {
			return common.BadRequest(fmt.Sprintf("'%s' is not a domain (expected e.g. example.com or *.example.com)", strings.TrimSpace(s)))
		}
	}
	return nil
}

// checkMagicLinkURL is the hosted rule for magicLinkUrl: https (http only for localhost), no
// credentials, no fragment.
func checkMagicLinkURL(v string) error {
	if v == "" {
		return nil
	}
	if len(v) > 2000 {
		return common.BadRequest("magicLinkUrl must be ≤ 2000 characters")
	}
	u, err := url.Parse(v)
	if err != nil || !u.IsAbs() || u.Host == "" {
		return common.BadRequest(fmt.Sprintf("magicLinkUrl '%s' is not a valid URL (expected e.g. https://app.example.com/signin)", v))
	}
	h := u.Hostname()
	local := h == "localhost" || h == "127.0.0.1" || h == "::1"
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return common.BadRequest("magicLinkUrl must be an https URL (http is allowed only for localhost)")
	}
	if u.User != nil {
		return common.BadRequest("magicLinkUrl may not carry a username or password")
	}
	if u.Fragment != "" || strings.Contains(v, "#") {
		return common.BadRequest("magicLinkUrl may not have a #fragment")
	}
	return nil
}

// EmailDomainAllowed reports whether an address is at one of `domains` (empty = any):
// "example.com" matches exactly, "*.example.com" any subdomain but not example.com itself.
func EmailDomainAllowed(domains []string, email string) bool {
	if len(domains) == 0 {
		return true
	}
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return false
	}
	host := strings.ToLower(email[at+1:])
	for _, d := range domains {
		if strings.HasPrefix(d, "*.") {
			if strings.HasSuffix(host, d[1:]) {
				return true
			}
		} else if host == d {
			return true
		}
	}
	return false
}

// MagicLink is the sign-in link: the tenant's page with ae_code and ae_identifier added.
func MagicLink(page, identifier, code string) string {
	u, err := url.Parse(page)
	if err != nil {
		return ""
	}
	q := u.Query()
	q.Set("ae_code", code)
	q.Set("ae_identifier", identifier)
	u.RawQuery = q.Encode()
	return u.String()
}

// signupCanEmail reports whether this signup form can ever produce an address to send a code to.
func signupCanEmail(s SignupConfig) bool {
	for _, f := range s.Fields {
		if (f.Key == s.IdentityField && f.Type == "email") || f.Key == "email" {
			return true
		}
	}
	return false
}
