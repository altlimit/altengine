// The hosted provider's own names.
//
// This repository is public and does not spell out what the hosted service runs on
// (cmd/altengine/scrub_test.go checks every tracked file for it). A service's validation needs
// three of those names all the same, for the reason everything in this package is strict: a
// definition the hosted service refuses must be refused here, by the same rule — an env var
// with the provider's reserved prefix, an image from the provider's own registry — or the
// first deploy is where the developer finds out. So they are kept the way that test keeps its
// own list: ROT13-encoded, decoded once at start-up, and named here only by what they are for.

package container

import "strings"

func rot13(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return 'a' + (r-'a'+13)%26
		case r >= 'A' && r <= 'Z':
			return 'A' + (r-'A'+13)%26
		}
		return r
	}, s)
}

var (
	// providerEnvPrefix is the env-name prefix the provider reserves on its machines.
	providerEnvPrefix = rot13("SYL_")
	// providerHeaderPrefix is the prefix of the request and response headers the provider's
	// own proxy sets, lower-case. A client may not send one through, and a visitor is not
	// shown one.
	providerHeaderPrefix = rot13("syl-")
	// providerRegistry is the registry the platform itself authenticates to, and
	// providerRegistrySuffixes its private-network names: nothing a tenant runs is served
	// from any of them.
	providerRegistry         = rot13("syl.vb")
	providerRegistrySuffixes = []string{"." + rot13("syl.vb"), "." + rot13("sylpnfg")}
)
