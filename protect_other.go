//go:build !windows

package main

// On a machine that is not Windows the settings are kept in a file closed to every other user. They are not
// sealed further.
func protect(plain []byte) ([]byte, error)    { return plain, nil }
func unprotect(sealed []byte) ([]byte, error) { return sealed, nil }
