//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package export

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"hegel.dev/go/hegel"
)

func TestGitRemoteIdentitySurvivesStorage(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		label := hegel.Text().Alphabet("abcdefghijklmnopqrstuvwxyz0123456789").MinSize(1).MaxSize(10)
		host := hegel.Draw(ht, label) + ".example.com"
		team := "Org-" + hegel.Draw(ht, label)
		repo := "Repo-" + hegel.Draw(ht, label)
		wireHost := strings.ToUpper(host) + hegel.Draw(ht, hegel.SampledFrom([]string{"", "."}))
		wirePath := team + hegel.Draw(ht, hegel.SampledFrom([]string{"/", "//"})) + repo +
			hegel.Draw(ht, hegel.SampledFrom([]string{"", ".git", ".git/"}))
		user := hegel.Draw(ht, hegel.SampledFrom([]string{"", "git@", "user-marker:password-marker@"}))
		suffix := hegel.Draw(ht, hegel.SampledFrom([]string{
			"", "?", "?token=query-marker", "#fragment-marker", "?token=query-marker#fragment-marker",
		}))

		for _, form := range []struct{ scheme, separator, wantPort string }{
			{"", ":", ""},
			{"ssh://", "/", ""},
			{"ssh://", ":22/", ""},
			{"ssh://", ":443/", ":443"},
			{"ssh://", ":2222/", ":2222"},
			{"https://", "/", ""},
			{"https://", ":443/", ""},
			{"https://", ":8443/", ":8443"},
		} {
			location := wireHost + form.separator + wirePath
			raw := form.scheme + user + location + suffix
			want := host + form.wantPort + "/" + team + "/" + repo
			stored := SanitizeGitRemoteForStorage(raw)
			// Only the transport and location survive, with no credentials or suffix.
			assert.Equal(ht, form.scheme+location, stored, raw)
			assert.Equal(ht, stored, SanitizeGitRemoteForStorage(stored), raw)
			for _, remote := range []string{raw, stored} {
				got, ok := NormalizeGitRemote(remote)
				assert.True(ht, ok, remote)
				assert.Equal(ht, want, got, remote)
			}
		}
	}, hegel.WithTestCases(200), hegel.WithDatabase(""))
}
