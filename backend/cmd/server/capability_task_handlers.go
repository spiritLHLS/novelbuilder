package main

import "strings"

func deploymentProfileSupportsVectorStore(profile string) bool {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "heavy", "complete":
		return true
	default:
		return false
	}
}
