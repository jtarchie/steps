// Package redact masks credentials in text that leaves the process. It is a stdlib-only leaf so that config, which may import nothing internal, masks what it renders for a page with the same rule shell uses for an error.
package redact

import (
	"regexp"
	"strings"
)

// urlUserinfo scans rendered shell (not a URL) for `scheme://...@`, stopping at whitespace, quotes and the authority's end (/ ? #) so an @ in a path or query is left alone; userinfo runs to the authority's LAST @, as url.Parse and curl read it, because an unescaped @ in a password is still password.
var urlUserinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://)([^\s/?#:'"]*)(:[^\s/?#'"]*)?@`)

// urlQuery finds a URL's query anywhere in text, up to whitespace, a quote or the fragment.
var urlQuery = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://[^\s?#'"]*\?)([^\s#'"]*)`)

// QueryValues masks the value of every query parameter of every URL in text and keeps the keys, so a reader still sees which parameters a URL carries; a query string is where API tokens ride.
func QueryValues(text string) string {
	return urlQuery.ReplaceAllStringFunc(text, func(match string) string {
		parts := urlQuery.FindStringSubmatch(match)

		pairs := strings.Split(parts[2], "&")
		for i, pair := range pairs {
			if key, _, ok := strings.Cut(pair, "="); ok {
				pairs[i] = key + "=" + mask
			}
		}

		return parts[1] + strings.Join(pairs, "&")
	})
}

// Command masks the credentials a URL in command carries, for any copy
// of a command that leaves the process as text: an error, a log line, a run
// event, a page. A source: is routinely rendered into a command as
// https://user:token@host, and errors are persisted and shown in the browser.
// The command that is EXECUTED is never redacted.
func Command(command string) string {
	return urlUserinfo.ReplaceAllStringFunc(command, func(match string) string {
		parts := urlUserinfo.FindStringSubmatch(match)
		if parts[3] == "" {
			return parts[1] + "***@"
		}

		return parts[1] + parts[2] + ":***@"
	})
}
