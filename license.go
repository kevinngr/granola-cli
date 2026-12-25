// Package granolacli carries the license text, so the binary can print it:
// a release is a bare executable, with no room for a LICENSE file beside it.
package granolacli

import _ "embed"

// License is this project's license.
//
//go:embed LICENSE
var License string
