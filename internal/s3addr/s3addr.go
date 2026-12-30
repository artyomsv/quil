// Package s3addr checks the address of an S3 storage. It is apart from
// internal/objstore so that the command, which only asks for the address, does
// not link the storage library.
package s3addr

import (
	"errors"
	"net"
	"net/url"
	"strings"
)

// Clean is raw as it is stored: without the spaces of a paste and the last slash.
func Clean(raw string) string { return strings.TrimSuffix(strings.TrimSpace(raw), "/") }

// Check accepts https anywhere, and http only to this computer or a
// private address, with a warning to show. Its errors do not repeat raw,
// which may hold a password.
func Check(raw string) (warning string, err error) {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return "", errors.New("the endpoint is not a URL")
	case u.Scheme != "https" && u.Scheme != "http":
		return "", errors.New("the endpoint must start with https:// or http://")
	case u.Hostname() == "":
		return "", errors.New("the endpoint has no host")
	case u.User != nil:
		return "", errors.New("the endpoint must not hold a user name or password")
	case u.Path != "" && u.Path != "/":
		return "", errors.New("the endpoint must not have a path")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return "", errors.New("the endpoint must not have a query or a fragment")
	case u.Scheme == "https":
		return "", nil
	}
	// A host name can resolve anywhere, so only localhost is taken by name.
	host := u.Hostname()
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback() && !ip.IsPrivate()) {
		return "", errors.New("http:// is allowed only for localhost and private addresses; use https://")
	}
	return "the connection to the storage is not encrypted", nil
}
