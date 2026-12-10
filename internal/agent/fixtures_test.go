package agent

import "strings"

// cfgURL is the source agent's base URL (host:port) as the transfer tests pass it to Pull.
func (e env) cfgURL() string { return strings.TrimPrefix(e.url, "http://") }
