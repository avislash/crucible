// Package hub embeds the hub stack's Compose file so `crucible init server`
// can install it without a source checkout.
package hub

import _ "embed"

// ComposeYAML is deploy/hub/compose.yaml exactly as committed. It is a
// template: `crucible init server` substitutes the image version, the bind
// address and the retention window before writing it to the hub folder.
//
//go:embed compose.yaml
var ComposeYAML []byte
