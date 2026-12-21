# Fork maintenance

This fork tracks the latest release of [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI). Releases are tags on upstream `main`, such as `v8.0.53`. The fork adds:

- Claude between-tools thinking ([docs/claude-between-tools.md](docs/claude-between-tools.md))
- Quota-aware chat routing with always-on session affinity, quota weights, ordered priority tiers and native Claude history preservation ([docs/quota-aware-chat-affinity.md](docs/quota-aware-chat-affinity.md))
- Clearing quota cooldowns when a usage poll sees an account's limits reset upstream, and a `/routing/cooldown/clear` endpoint to clear cooldowns and cached quota readings by hand ([docs/quota-aware-chat-affinity.md](docs/quota-aware-chat-affinity.md#recover-when-limits-are-reset-upstream))
- Same-account retries for brief upstream errors (`routing.transient-retries`)
- Quota history and per-session prompt cache usage reports in the v8 management API ([docs/management-api-v8.md](docs/management-api-v8.md))
- Chat history capture to ClickHouse, storing each message once ([docs/chat-history.md](docs/chat-history.md))
- Automatic Codex, Claude, and xAI model discovery and local model files, with no restart or rebuild

The fork is kept as a short stack of commits on top of upstream and rebased, not merged, so the fork's changes stay readable as one diff against upstream.

## Add models without a rebuild

The proxy checks active Codex, Claude, and xAI accounts at startup, every 10 minutes, after account changes, and on a management catalog refresh. Each provider refreshes independently. A timeout, incomplete response, or failed check keeps the last good list for that account and route. All three providers keep their last good lists during cooldowns, temporary errors, and token expiry. The proxy pauses discovery for each affected account until it recovers. Disabling or removing a Claude or xAI account clears its list. Changing its route starts a separate lookup. The shared Codex list clears when the last enabled Codex OAuth account is disabled or removed. `--local-model` skips live discovery and keeps local file reloads active.

The remote `models.json` catalog refreshes every three hours and has an embedded fallback. Live discovery adds missing IDs. If the base catalog later adds the same ID, its definition takes priority. Local files override both sources. Changes to the base catalog and local overrides update account access even when the combined catalog stays the same. API-key model lists and exclusions still control registration. Account prefixes and aliases apply as usual. Each refresh also updates API-key aliases.

Claude and xAI requests use the selected account's model settings. For shared catalog lookups, the proxy combines capabilities from official listings of the same new model. If discovery omits thinking or reasoning support, the proxy passes those request settings through. If the provider explicitly reports no support, the proxy removes them.

- **Codex** checks `https://chatgpt.com/backend-api/codex/models` with OAuth, starting with Pro. It adds missing models to Team, Plus, Pro, and the Codex client catalog.
- **Claude** reads up to 20 pages of 100 models from `https://api.anthropic.com/v1/models`. Max and Pro both listed the same 16 IDs in the December 21, 2026 check, including Opus and Sonnet 5.6. The proxy keeps each account's results separate. It preserves older base IDs that Anthropic has never listed during this run. Once Anthropic lists an ID, removing an account cannot give another account access to it. Only adaptive models use effort levels. Models with explicit thinking budgets accept 1,024 to 128,000 tokens.
- **xAI** checks `https://cli-chat-proxy.grok.com/v1/models` for Grok CLI OAuth. With `using_api: true` or an API key, it checks `<base_url>/models` (default `https://api.x.ai/v1/models`). The CLI listed four IDs and the API listed 12 with the same OAuth account. After a successful check, the account uses only its route's listed models, built-in image, video and speech models, and local overrides. The API's optional `/v1/language-models` response supplies input and output types for matching IDs. The CLI supplies reasoning levels and search support, but no creation date or input types. If the optional lookup fails or omits a model, the proxy keeps the last input and output types for that model on that route. New models default to text when types are missing.

Claude and xAI discovery reads configured keys and keys in account files. Claude sends API keys to Anthropic in `x-api-key` and uses bearer authentication on custom gateways. Claude OAuth tokens, including those in key entries, use the Claude TLS client and OAuth beta header. On Anthropic routes, account headers cannot replace the required protocol headers or set `Accept-Encoding`.

Claude and xAI honor custom HTTPS endpoints for both OAuth and API keys. Custom endpoints use bearer authentication. xAI keeps the configured endpoint when `using_api` is absent or false and sends Grok CLI identity headers only to the official chat proxy. Models from custom endpoints stay on that account. A custom Claude gateway can add only `claude-*` IDs through discovery. Use an explicit `models` list for other IDs, or a local file for a provider-wide override.

Catalog requests use account headers and the account's proxy or the global proxy. The destination and authentication come from the account route. The proxy does not follow redirects. If discovery has never succeeded, the base catalog and local files remain available. A catalog listing does not guarantee access to inference.

Put `*.json` files in `extra-models` next to `config.yaml`, or set `CLIPROXY_EXTRA_MODELS_DIR`. The proxy checks for changes every three seconds. Files apply in name order. The last entry for an ID replaces the full definition. Remove the file to restore the previous definition.

Use provider or tier keys from `models.json` (`grok` also works for `xai`). For example:

```json
{"claude":[{"id":"claude-example","object":"model","owned_by":"anthropic","type":"claude","display_name":"Claude Example"}]}
```

For Codex, you can instead save one complete object from the `models` array in `~/.codex/models_cache.json` as a file. This adds the model to all three paid tiers and the Codex client catalog. To change only one tier, use an array under `codex-team`, `codex-plus`, or `codex-pro`. Local files do not grant account access to a model.

## Keep upstream files nearly untouched

Every line the fork changes in a file that also exists upstream can conflict on the next rebase. New files never conflict. So:

- Put fork logic in fork-owned files in the same package. Leave a one-line hook in the upstream file: a call, a field, a route.
- Never reindent upstream code. Instead of `if fork { ... } else { <upstream> }`, return early into a fork function at the top so the upstream body stays byte-identical. The Claude executor's native-history path (`claude_executor_native*.go`) is the example.
- Never make gofmt realign upstream lines. Put fork fields in their own block after a blank line, embed a fork-owned struct, or assign after a composite literal.
- Put fork tests in fork-owned `_test.go` files, not appended to upstream test files.
- Prefer keeping upstream config fields and overriding their value in one place over deleting them. For example, `routing.session-affinity` is forced on in `internal/config/fork.go`, so upstream code and tests that use the field still apply unchanged.
- Some changes have to edit upstream logic in place, such as ordered routing across priority tiers or the transient-retry flow in the stream conductor. Keep those edits as small as the behavior allows.

`scripts/fork-footprint.sh` lists the fork's changes in upstream-owned files, largest first. It exits 1 if any of those changes are whitespace only. Run it before committing fork work, and check that its totals did not grow without a reason.

## Syncing with upstream

The fork follows upstream releases, not every commit on upstream `main`, so it only moves to code upstream has shipped.

```bash
git fetch origin --tags
tag=$(gh release view --repo router-for-me/CLIProxyAPI --json tagName -q .tagName)
git branch -f backup/master-pre-sync master   # cheap undo point
git rebase "$tag"                             # rerere remembers past resolutions
gofmt -l $(git diff --name-only --diff-filter=AM "$tag" -- '*.go')
go build ./... && go vet ./... && go test ./...
scripts/fork-footprint.sh "$tag"
git push --force-with-lease fork master
```

When a test fails after a rebase, run it on a plain worktree of the release tag before blaming the fork. Upstream sometimes ships failing or timing-sensitive tests.

When resolving a conflict, keep both sides when both sides only add lines. When upstream changes code next to a fork hook, take upstream's version and re-add the hook. Do not carry an old copy of upstream code forward.

Keep the stack at a few commits. Fold fixes to fork features into the existing commits (`git commit --fixup` then `git rebase -i --autosquash "$tag"`), because every extra commit is another possible rebase stop.
