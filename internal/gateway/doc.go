// Package gateway implements the CC Team data-plane: it terminates the public
// Anthropic Messages (/v1/messages) and OpenAI Responses (/v1/responses) APIs,
// authenticates virtual keys, selects an upstream profile, proxies the request
// (buffered JSON or raw SSE streaming), and emits one usage event per request.
//
// The gateway is transport-only: user/point/quota state, persistence and
// scheduling live in the store and policy layers behind injected interfaces
// (see Deps). It depends on internal/{config,state,quota,points,biztime,
// observability,schedule} only.
package gateway
