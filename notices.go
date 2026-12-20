// Package granolacli carries the license texts, so the binary can print them:
// a release is a bare executable, with no room for a LICENSE file beside it.
package granolacli

import _ "embed"

// License is this project's own license.
//
//go:embed LICENSE
var License string

// ThirdPartyNotices holds the license texts of the code the binary includes.
//
//go:embed THIRD_PARTY_NOTICES.md
var ThirdPartyNotices string
