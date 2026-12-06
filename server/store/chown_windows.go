//go:build !unix

package store

func matchDirOwnership(_, _ string) {}
