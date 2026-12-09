// Package workspaceroot calls a module that only the go.work names.
package workspaceroot

import "example.com/go-module-with-workspace/member"

// Answer is what the member says.
func Answer() int {
	return member.Answer()
}
