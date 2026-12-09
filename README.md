# waynedevvn/codex2api: e18 fork

- `e18-patches`: the e18 patches on top of an upstream tag (rebase/cherry-pick target).
- `e18-ci` (default branch): only the sync workflow. Every 6 h it builds the newest upstream release + `e18-patches`
  and publishes `vX.Y.Z-e18`; the codex2api admin "Update" button on cli.e18.us installs it.
- Upstream PR for the relay prompt_cache_key patch: james-6-23/codex2api#975.
