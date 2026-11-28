package parser

import (
	"regexp"
	"strings"

	"go.kenn.io/agentsview/internal/export"
)

// PushTarget identifies an existing GitHub branch updated by a push.
type PushTarget struct {
	Host, Repository, Branch string
}

var pushUpdateRE = regexp.MustCompile(`^\s*\+?\s*[0-9a-fA-F]+\.\.{1,2}[0-9a-fA-F]+\s+(\S+)\s+->\s+(\S+)(?:\s+\(forced update\))?\s*$`)

// PushTargets extracts successful branch updates from git's push report.
func PushTargets(output string) []PushTarget {
	var targets []PushTarget
	var host, repo string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "To ") {
			host, repo = "", ""
			remote, ok := export.NormalizeGitRemote(strings.TrimPrefix(line, "To "))
			if ok {
				parts := strings.Split(remote, "/")
				if len(parts) == 3 && parts[0] == "github.com" {
					host, repo = parts[0], strings.Join(parts[1:], "/")
				}
			}
			continue
		}
		if host == "" {
			continue
		}
		match := pushUpdateRE.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		if strings.HasPrefix(match[1], "refs/tags/") {
			continue
		}
		branch := match[2]
		if strings.HasPrefix(branch, "refs/") && !strings.HasPrefix(branch, "refs/heads/") {
			continue
		}
		branch = strings.TrimPrefix(branch, "refs/heads/")
		targets = append(targets, PushTarget{host, repo, branch})
	}
	return targets
}
