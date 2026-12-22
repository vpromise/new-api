# Routing Claude conversations with thinking signatures

The gateway prefers the channel that issued the latest recognized thinking signature. A signature is scoped to the user, API token, model and group. The gateway keeps its issuer separate from a successful failover destination. The proxy can also pin a recognized signature to the issuing credential inside the authorized pool.

## Configuration

Both features are opt-in. Enable channel affinity and set `CLAUDE_NATIVE_ROUTE_AFFINITY=true` on the gateway. Set `CLAUDE_THINKING_AFFINITY=true` on the proxy for credential affinity and structured quota signals. Use these signals only between trusted components. Keep the proxy behind the gateway.

The gateway variable `CLAUDE_SIGNED_FAILOVER` accepts a JSON array. Each entry describes one tested direction.

| Field | Meaning |
| --- | --- |
| `model` | Exact client model ID |
| `from` | Numeric issuing channel ID |
| `to` | Numeric alternate channel ID |
| `tools` | Allow moving an active tool result to another channel only after testing that direction. Defaults to false. |

Use one destination per source and model. The first applicable entry wins. Test the reverse direction separately. Omit the array to keep the original strict routing behavior. Revalidate the pairing after any change to accounts, pools, model mappings, headers, prompt handling or upstream compatibility.

Only native `/v1/messages` with a fixed group can migrate. Both channels must use Anthropic body passthrough, identical header override settings, single gateway keys and no model mapping. The destination must be enabled and match the requested model, group and filters. Explicit pins remain authoritative.

## Failure and recovery

- A confirmed shared quota rejection can move a signed request once within the retry budget. A single credential rejection blocks only the signed route unless the proxy establishes full pool exhaustion. A generic 429 or 5xx does not authorize moving a signed conversation.
- A disabled channel or a confirmed missing issuer can trigger the same compatibility checks. An incompatible disabled route returns 409. A cached quota cooldown with no eligible alternate returns 429 and a retry delay.
- The gateway never edits the original signed history for migration. A successful handoff keeps subsequent turns on the destination even if the original channel recovers. The original signature issuer stays unchanged. A truncated stream, cancellation or failure cannot establish that preference. A signature rejection blocks repeated transfer of that history to the same target.
- Returning a tool result to the destination that issued the call is a continuation. Without cross-channel tool permission, every result in the active user turn must match both the preceding assistant and a recorded call from that destination. Consecutive user messages form one turn.
- The provider may discard previous thinking during failover. Missing diagnostics leave retention unconfirmed. The gateway records these outcomes separately from completion and passes the original response through without injecting a notice or retrying an already delivered response.
- Inspect the admin request decision flow for the source, target, cooldown, expected reset and thinking result. No signature values are needed for this check.
- Signature entries have a one-hour TTL. The proxy cache and the in-flight migration guard are process-local. Use consistent routing to the same instances. Repeated requests after cache expiry or restart may lack an issuer record.
