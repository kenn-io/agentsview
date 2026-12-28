package coretest

import "strings"

func NormalizeSQL(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
