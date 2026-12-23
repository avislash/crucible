// Package gw implements crucible-gw, the Anthropic pass-through.
//
// Requests under /anthropic/ are forwarded to https://api.anthropic.com with
// the prefix removed. Headers and bodies are left as received, except that
// Accept-Encoding is set to "gzip, identity" so replies stay decodable by the
// side recorder. The upstream is a constant: there is no flag, environment
// variable, config file or exported setting that changes it, because the
// request's Authorization header carries the user's Claude sign-in token and
// must only ever reach Anthropic.
//
// /anthropic without the trailing slash is not forwarded and gets 404.
// GET /healthz answers 200 "ok".
//
// When a Sink is configured, POST /anthropic/v1/messages calls are also read on
// the side: a bounded copy of the request body and an incremental copy of the
// response (decompressed only in the side copy) become model.request,
// tool.intent and model.response events. A call that is forwarded without
// recording because the machine token is missing, invalid, revoked, internal,
// or the lookup failed emits a gap event with reason unrecorded (metadata only,
// rate-limited per cause and Claude session). GET
// /anthropic/v1/crucible/recording answers the recording self-check locally
// without forwarding upstream. The side copy never delays, alters or buffers
// the bytes forwarded to the client. Events carry metadata only; request and
// response text is not stored in this milestone.
package gw
