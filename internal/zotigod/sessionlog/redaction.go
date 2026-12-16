package sessionlog

import "regexp"

// secretPattern matches credentials that commands and URLs commonly carry:
// a bearer token, or key=value or key: value pairs
// whose key names a secret. The value is replaced, the key kept.
var secretPattern = regexp.MustCompile(`(?i)(bearer\s+|\b[\w-]*(?:token|secret|password|passwd|api[_-]?key|access[_-]?key)[\w-]*["']?\s*[=:]\s*)("(?:\\.|[^"\\])*(?:"|\\?$)|'(?:\\.|[^'\\])*(?:'|\\?$)|[^\s"'&]+)`)

// A header may contain several quoted parameters. Mask the entire line
// unless a complete shell-quoted header contains one simple credential.
var authorizationPattern = regexp.MustCompile(`(?i)('authorization:\s*(?:bearer|basic|token)\s+)[a-z0-9._~+/-]+=*(')|(authorization["']?\s*:\s*(?:(?:bearer|basic|token)\s+)?)[^\r\n]+`)

// RedactSecrets masks common credentials in display summaries.
func RedactSecrets(text string) string {
	text = authorizationPattern.ReplaceAllString(text, "${1}${3}***${2}")
	return secretPattern.ReplaceAllString(text, "${1}***")
}
