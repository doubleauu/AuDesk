// Package version allows a separately built server to identify itself without
// changing the protocol or the versions of client artifacts.
package version

import "audesk/protocol"

var Current = protocol.Version
