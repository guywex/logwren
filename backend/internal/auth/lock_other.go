//go:build !unix

package auth

// lockUsers does nothing here: do not change users from two places at once.
func lockUsers(string) (unlock func(), err error) { return func() {}, nil }
