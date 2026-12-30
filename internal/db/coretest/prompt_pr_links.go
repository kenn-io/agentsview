package coretest

import "go.kenn.io/agentsview/internal/db"

func PrLinkURLs(links []db.PRLink) []string {
	urls := make([]string, len(links))
	for i, link := range links {
		urls[i] = link.URL
	}
	return urls
}
