package store

import "strings"

// sqliteURIEscaper escapes the characters SQLite gives a meaning in a file: URI. Without it a '#'
// in the path (in $HOME, $XDG_CACHE_HOME or a username) ends the path at the '#', so SQLite opens
// another file, with the umask's mode, outside the 0700 directory; a '?' does the same, and a
// '%XX' is decoded. '%' is escaped first so an already-literal percent survives the round trip.
var sqliteURIEscaper = strings.NewReplacer("%", "%25", "#", "%23", "?", "%3f")

// SQLiteURI is the "file:" URI that names path exactly, with the URI-special characters escaped.
// Every caller that builds a "file:"+path SQLite DSN must use this, not a raw string, or a '#' or
// '?' in path opens the wrong file.
func SQLiteURI(path string) string { return "file:" + sqliteURIEscaper.Replace(path) }
