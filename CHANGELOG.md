# Changelog

All notable changes to sting are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project aims
to adhere to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [1.4.0](https://github.com/skaphos/sting/compare/v1.3.0...v1.4.0) (2026-12-16)


### Features

* **credentials:** remove the ambient GitHub token opt-in ([#172](https://github.com/skaphos/sting/issues/172)) ([7a3b082](https://github.com/skaphos/sting/commit/7a3b0823676f3d4626c85e6a1f73011125d251b9))


### Bug Fixes

* **apibudget,ghclient:** track quota per resource and skip search truncation probe ([#180](https://github.com/skaphos/sting/issues/180)) ([88b44de](https://github.com/skaphos/sting/commit/88b44dea49e9fe6da72fc1e51a485b0111612c13))
* **auth:** drop unused gist and read:org OAuth scopes and document repo write access ([#177](https://github.com/skaphos/sting/issues/177)) ([19e78cd](https://github.com/skaphos/sting/commit/19e78cd3049fb10ad561b16675081faedc53fd46))
* **config:** reject dot path segments and unsafe characters in repo, org and GitLab paths ([#178](https://github.com/skaphos/sting/issues/178)) ([f8fefd0](https://github.com/skaphos/sting/commit/f8fefd0dcc9f474e9993fc8d54246ff1c719c676))
* **config:** stop sending tokens to hosts sting did not choose ([#185](https://github.com/skaphos/sting/issues/185)) ([fbee6ee](https://github.com/skaphos/sting/commit/fbee6ee1ca7e46a32174d036aa0aa8f65756ab66))
* **config:** treat a date-only until as covering the whole UTC day ([#176](https://github.com/skaphos/sting/issues/176)) ([4d1fa3f](https://github.com/skaphos/sting/commit/4d1fa3ff3b3256f8fc781482900b7d56d7168412))
* **credentials:** keep one credential per host and require consent for plaintext ([#186](https://github.com/skaphos/sting/issues/186)) ([410200b](https://github.com/skaphos/sting/commit/410200b42591c7935a9b35cfd751aecc1e364786))
* **deps:** bump Go to 1.27.5 and update dependencies for the December 2026 security release ([#193](https://github.com/skaphos/sting/issues/193)) ([07af142](https://github.com/skaphos/sting/commit/07af142768dca820d3caf433a8430830658f9482))
* **deps:** update all dependencies and keep partial results with MCP go-sdk 1.9 ([#194](https://github.com/skaphos/sting/issues/194)) ([f8437c0](https://github.com/skaphos/sting/commit/f8437c0a7b0fb96c03e1c42e8fcc727f84a65d9e))
* **ghclient:** enrich commit detail within the request budget deterministically ([#184](https://github.com/skaphos/sting/issues/184)) ([ca75e90](https://github.com/skaphos/sting/commit/ca75e905bcc2fa0e52371f7017e51b9cdba75658))
* **ghclient:** scan org repos most-recently-pushed first and stop at stale ones ([#174](https://github.com/skaphos/sting/issues/174)) ([e049023](https://github.com/skaphos/sting/commit/e04902351c4c2f947464ebdeefa3bdf2c74bf8cd))
* **ghclient:** wait out short GitHub rate limits with a shared governor ([#189](https://github.com/skaphos/sting/issues/189)) ([8f33c44](https://github.com/skaphos/sting/commit/8f33c44902c1c42060d705799c4e44b5e9212b23))
* **mcpserver:** soft per-call deadline with partial results, and provider body cap ([#188](https://github.com/skaphos/sting/issues/188)) ([7fd2eb5](https://github.com/skaphos/sting/commit/7fd2eb5016ba28bfa660de3caf1a3b0af1da955c))
* **mcp:** steer callers to cheap scopes and make budget-stop advice actionable ([#179](https://github.com/skaphos/sting/issues/179)) ([afca487](https://github.com/skaphos/sting/commit/afca487b6a341de83b6151d891d4193c0c550cfd))


### Performance Improvements

* **ghclient:** admit inbox PRs from the relationship search that matched ([#187](https://github.com/skaphos/sting/issues/187)) ([14705e2](https://github.com/skaphos/sting/commit/14705e2424bb16e58ceadd02ad9cbc193307d043))
* **ghclient:** bound PR activity discovery by the window start ([#181](https://github.com/skaphos/sting/issues/181)) ([d20aad6](https://github.com/skaphos/sting/commit/d20aad6dfe464ea3d3f043afedbdb13a9d87034f))
* **ghclient:** discover org-scope PR activity through org-qualified search ([#183](https://github.com/skaphos/sting/issues/183)) ([63b4e52](https://github.com/skaphos/sting/commit/63b4e52c7a6d1b98e26f93d8377fc18b5eeddcc1))
* **ghclient:** skip PR lifecycle history when record fields decide the window ([#182](https://github.com/skaphos/sting/issues/182)) ([d521fd6](https://github.com/skaphos/sting/commit/d521fd637085247f7d6aa42769993e4c1af22613))

## [1.3.0](https://github.com/skaphos/sting/compare/v1.2.1...v1.3.0) (2026-10-12)


### Features

* **cli:** report credential source with --verbose ([#45](https://github.com/skaphos/sting/issues/45)) ([#163](https://github.com/skaphos/sting/issues/163)) ([ec12558](https://github.com/skaphos/sting/commit/ec12558451ae279ec974f8e5d659384be6a688d7))


### Bug Fixes

* **release:** drop deprecated cask postflight quarantine hook ([#161](https://github.com/skaphos/sting/issues/161)) ([fe35bc8](https://github.com/skaphos/sting/commit/fe35bc8b1e5eeeca1612339e571d1b772ec29d47))

## [1.2.1](https://github.com/skaphos/sting/compare/v1.2.0...v1.2.1) (2026-09-06)


### Bug Fixes

* **mcp:** forward dedicated credential variables during runtime installation ([#155](https://github.com/skaphos/sting/issues/155)) ([fb0afc0](https://github.com/skaphos/sting/commit/fb0afc04045c385c686453b93957512d3ab06e2e))

## [1.2.0](https://github.com/skaphos/sting/compare/v1.1.0...v1.2.0) (2026-09-05)


### Features

* add PR activity query and personal PR inbox ([#154](https://github.com/skaphos/sting/issues/154)) ([50eb9df](https://github.com/skaphos/sting/commit/50eb9dfff401af76f97e498098163a3850429f19))


### Bug Fixes

* disclose query completeness and window date semantics ([#152](https://github.com/skaphos/sting/issues/152)) ([742bb34](https://github.com/skaphos/sting/commit/742bb34971b696cc3f3577f9c5011c42f7db709a))
* preserve bounded provider query evidence ([#148](https://github.com/skaphos/sting/issues/148)) ([1beef4d](https://github.com/skaphos/sting/commit/1beef4db5ea5031e358fef307dfedee507ad21fe)), closes [#130](https://github.com/skaphos/sting/issues/130) [#131](https://github.com/skaphos/sting/issues/131) [#135](https://github.com/skaphos/sting/issues/135) [#137](https://github.com/skaphos/sting/issues/137)
* preserve complete and partial activity evidence ([#151](https://github.com/skaphos/sting/issues/151)) ([b6f95e5](https://github.com/skaphos/sting/commit/b6f95e5bab72f41727d773355713f096331710e3))
* preserve configuration integrity during setup ([#150](https://github.com/skaphos/sting/issues/150)) ([fd28871](https://github.com/skaphos/sting/commit/fd2887199faf3117977bdf3c58c833703b9081aa)), closes [#139](https://github.com/skaphos/sting/issues/139) [#140](https://github.com/skaphos/sting/issues/140) [#143](https://github.com/skaphos/sting/issues/143)

## [1.1.0](https://github.com/skaphos/sting/compare/v1.0.0...v1.1.0) (2026-07-26)


### Features

* **activity:** repository activity digest, cost-bounded by construction ([#119](https://github.com/skaphos/sting/issues/119)) ([2c21d8e](https://github.com/skaphos/sting/commit/2c21d8e987aced803380a041a9bbe5f720eff82e))
* add commit file and diff evidence ([#12](https://github.com/skaphos/sting/issues/12)) ([1c8369b](https://github.com/skaphos/sting/commit/1c8369b4dda6d6cd05792e23050fc2a94b1d5639))
* add commit-query core ([1674079](https://github.com/skaphos/sting/commit/16740799d7bc457135a660ca9b63a9831757438a))
* add explicit "query" subcommand ([#16](https://github.com/skaphos/sting/issues/16)) ([3d1bc3e](https://github.com/skaphos/sting/commit/3d1bc3e4494c4cb00f4e50dfb042173e818b475f))
* add GitLab commit provider ([#6](https://github.com/skaphos/sting/issues/6)) ([8e9823a](https://github.com/skaphos/sting/commit/8e9823a568ccb5f07f6881bbf5509d8691a41ac4))
* add MCP server with read-only get_commits tool ([37c3616](https://github.com/skaphos/sting/commit/37c361625c7cc892468aed683a981511f326edff))
* add multi-runtime MCP installer ([48d09bf](https://github.com/skaphos/sting/commit/48d09bfb45fa8fe678f93a79329335b324a29ff7))
* add OAuth App authentication for GitHub and GitLab (SKA-466) ([#13](https://github.com/skaphos/sting/issues/13)) ([7d39af3](https://github.com/skaphos/sting/commit/7d39af385f8937178319c668bf970c222dec9238))
* **cli:** verbose `auth login <provider>` + accept ADR 0008 ([#44](https://github.com/skaphos/sting/issues/44)) ([95482ba](https://github.com/skaphos/sting/commit/95482ba487d5324cb9d50ad64884fdac0641f91e))
* **dist:** conform to DECISIONS/0001 distribution channels ([#122](https://github.com/skaphos/sting/issues/122)) ([cfb6dad](https://github.com/skaphos/sting/commit/cfb6dad699670416096be64cacec8ccbcf3721fe))
* make organization search functional + dependency refresh (SKA-475, SKA-503) ([#20](https://github.com/skaphos/sting/issues/20)) ([a144a7e](https://github.com/skaphos/sting/commit/a144a7e10732f6b76a5d9cc6baa4eb24b486d082))
* wire cobra CLI with viper config and the sting binary ([14e4f8b](https://github.com/skaphos/sting/commit/14e4f8b6e2eacc7565c1497a245ad93ecfcde2a8))


### Bug Fixes

* **cli,server,config:** stop token leak, add MCP panic recovery, harden config ([#33](https://github.com/skaphos/sting/issues/33)) ([438d1d6](https://github.com/skaphos/sting/commit/438d1d6b377094224acfe3cf16638bf2d9e60a65))
* **clients:** prevent query injection, rate-limit masking, and window drift ([#34](https://github.com/skaphos/sting/issues/34)) ([70a1035](https://github.com/skaphos/sting/commit/70a10354ed760adbdbc31de636ae3d52695f4dc2))
* **credentials:** honor isolation contract and stop losing credentials ([#32](https://github.com/skaphos/sting/issues/32)) ([71c7c9a](https://github.com/skaphos/sting/commit/71c7c9a6e572825f78889fc09ea2407a3d6639b4))
* **deps:** bump Go to 1.26.5 and refresh modules, tools, and CI actions ([#29](https://github.com/skaphos/sting/issues/29)) ([b484575](https://github.com/skaphos/sting/commit/b484575c1a016ea4af0917914f20cd448f48e64a))
* **mcpinstall:** stop destroying user config on install/uninstall ([#35](https://github.com/skaphos/sting/issues/35)) ([4ae52a5](https://github.com/skaphos/sting/commit/4ae52a5eb5139a76b00a7d626a146d40a92a6177))
* repair inert golangci-lint v2 config, dead coverage-skip branch, stale docs ([#31](https://github.com/skaphos/sting/issues/31)) ([5aa14a0](https://github.com/skaphos/sting/commit/5aa14a044893af7d9fd8abf7bedd3f27949aa94c))
* skip unreadable repos in org scope instead of aborting the scan ([#23](https://github.com/skaphos/sting/issues/23)) ([e2d1654](https://github.com/skaphos/sting/commit/e2d165436f0354baa8e65fda97532e7344e2dd33))


### Performance Improvements

* **clients:** bound routine queries by default ([#37](https://github.com/skaphos/sting/issues/37)) ([4affd0b](https://github.com/skaphos/sting/commit/4affd0b18300d0edce413c332719198024232669))
* **clients:** fetch per-commit detail concurrently ([#36](https://github.com/skaphos/sting/issues/36)) ([f392a6a](https://github.com/skaphos/sting/commit/f392a6a087d593999e6f82fdbf0a78797c4da7ee))

## [0.0.7](https://github.com/skaphos/sting/compare/v0.0.6...v0.0.7) (2026-07-12)


### Performance Improvements

* **clients:** bound routine queries by default ([#37](https://github.com/skaphos/sting/issues/37)) ([4affd0b](https://github.com/skaphos/sting/commit/4affd0b18300d0edce413c332719198024232669))

## [0.0.6](https://github.com/skaphos/sting/compare/v0.0.5...v0.0.6) (2026-07-11)


### Bug Fixes

* **cli,server,config:** stop token leak, add MCP panic recovery, harden config ([#33](https://github.com/skaphos/sting/issues/33)) ([438d1d6](https://github.com/skaphos/sting/commit/438d1d6b377094224acfe3cf16638bf2d9e60a65))
* **clients:** prevent query injection, rate-limit masking, and window drift ([#34](https://github.com/skaphos/sting/issues/34)) ([70a1035](https://github.com/skaphos/sting/commit/70a10354ed760adbdbc31de636ae3d52695f4dc2))
* **credentials:** honor isolation contract and stop losing credentials ([#32](https://github.com/skaphos/sting/issues/32)) ([71c7c9a](https://github.com/skaphos/sting/commit/71c7c9a6e572825f78889fc09ea2407a3d6639b4))
* **deps:** bump Go to 1.26.5 and refresh modules, tools, and CI actions ([#29](https://github.com/skaphos/sting/issues/29)) ([b484575](https://github.com/skaphos/sting/commit/b484575c1a016ea4af0917914f20cd448f48e64a))
* **mcpinstall:** stop destroying user config on install/uninstall ([#35](https://github.com/skaphos/sting/issues/35)) ([4ae52a5](https://github.com/skaphos/sting/commit/4ae52a5eb5139a76b00a7d626a146d40a92a6177))
* repair inert golangci-lint v2 config, dead coverage-skip branch, stale docs ([#31](https://github.com/skaphos/sting/issues/31)) ([5aa14a0](https://github.com/skaphos/sting/commit/5aa14a044893af7d9fd8abf7bedd3f27949aa94c))


### Performance Improvements

* **clients:** fetch per-commit detail concurrently ([#36](https://github.com/skaphos/sting/issues/36)) ([f392a6a](https://github.com/skaphos/sting/commit/f392a6a087d593999e6f82fdbf0a78797c4da7ee))

## [0.0.5](https://github.com/skaphos/sting/compare/v0.0.4...v0.0.5) (2026-06-30)


### Bug Fixes

* skip unreadable repos in org scope instead of aborting the scan ([#23](https://github.com/skaphos/sting/issues/23)) ([e2d1654](https://github.com/skaphos/sting/commit/e2d165436f0354baa8e65fda97532e7344e2dd33))

## [0.0.4](https://github.com/skaphos/sting/compare/v0.0.3...v0.0.4) (2026-06-22)


### Features

* add commit file and diff evidence ([#12](https://github.com/skaphos/sting/issues/12)) ([1c8369b](https://github.com/skaphos/sting/commit/1c8369b4dda6d6cd05792e23050fc2a94b1d5639))
* add commit-query core ([1674079](https://github.com/skaphos/sting/commit/16740799d7bc457135a660ca9b63a9831757438a))
* add explicit "query" subcommand ([#16](https://github.com/skaphos/sting/issues/16)) ([3d1bc3e](https://github.com/skaphos/sting/commit/3d1bc3e4494c4cb00f4e50dfb042173e818b475f))
* add GitLab commit provider ([#6](https://github.com/skaphos/sting/issues/6)) ([8e9823a](https://github.com/skaphos/sting/commit/8e9823a568ccb5f07f6881bbf5509d8691a41ac4))
* add MCP server with read-only get_commits tool ([37c3616](https://github.com/skaphos/sting/commit/37c361625c7cc892468aed683a981511f326edff))
* add multi-runtime MCP installer ([48d09bf](https://github.com/skaphos/sting/commit/48d09bfb45fa8fe678f93a79329335b324a29ff7))
* add OAuth App authentication for GitHub and GitLab (SKA-466) ([#13](https://github.com/skaphos/sting/issues/13)) ([7d39af3](https://github.com/skaphos/sting/commit/7d39af385f8937178319c668bf970c222dec9238))
* make organization search functional + dependency refresh (SKA-475, SKA-503) ([#20](https://github.com/skaphos/sting/issues/20)) ([a144a7e](https://github.com/skaphos/sting/commit/a144a7e10732f6b76a5d9cc6baa4eb24b486d082))
* wire cobra CLI with viper config and the sting binary ([14e4f8b](https://github.com/skaphos/sting/commit/14e4f8b6e2eacc7565c1497a245ad93ecfcde2a8))

## [0.0.3](https://github.com/skaphos/sting/compare/v0.0.2...v0.0.3) (2026-05-31)


### Features

* add commit file and diff evidence ([#12](https://github.com/skaphos/sting/issues/12)) ([87a3fd1](https://github.com/skaphos/sting/commit/87a3fd18340ffd034cad0092c3dd33d1e2c19142))
* add OAuth App authentication for GitHub and GitLab (SKA-466) ([#13](https://github.com/skaphos/sting/issues/13)) ([dd37ea4](https://github.com/skaphos/sting/commit/dd37ea4d0d3f11026c2fa841d85043fa933863e4))

## [0.0.2](https://github.com/skaphos/sting/compare/v0.0.1...v0.0.2) (2026-05-30)


### Features

* add commit-query core ([a1615cd](https://github.com/skaphos/sting/commit/a1615cd8af1e207e8ee7744c0e4b335f935cd73f))
* add GitLab commit provider ([#6](https://github.com/skaphos/sting/issues/6)) ([51acee1](https://github.com/skaphos/sting/commit/51acee163105dd0c3e8437908ff80a6d5edbff44))
* add MCP server with read-only get_commits tool ([6bf285e](https://github.com/skaphos/sting/commit/6bf285e72ca379fd096744c50bd7ab230d7e77e2))
* add multi-runtime MCP installer ([c88615c](https://github.com/skaphos/sting/commit/c88615c631d506229d59e979f93c824ce26de192))
* wire cobra CLI with viper config and the sting binary ([97cd171](https://github.com/skaphos/sting/commit/97cd171c8a7710e9c4a551ecc84adf9deb6c7bff))

## [Unreleased]

### Added
- GitLab provider support for repository and group-scoped commit queries via
  `--provider gitlab`, `gitlab_token` / `STING_GITLAB_TOKEN`, and
  `gitlab_base_url` / `STING_GITLAB_BASE_URL`. GitLab `search` scope is not
  supported in this first pass; use `repos` or `org`.
- Query a GitHub user's commits over a time window, as a local CLI
  (`sting --author <user> --window <window>`) or as an MCP server (`sting mcp`)
  exposing a single read-only `get_commits` tool over stdio.
- Three discovery scopes: `search` (commit-search index), `repos` (explicit
  `owner/repo` list), and `org` (enumerate an org's repositories).
- `search` scope accepts `--org` / `--repos` qualifiers, scoping the search
  index into a private org or repo set the token can access.
- Output as Markdown (grouped by repository, newest first) or JSON.
- Flexible time windows (`7d`, `2w`, `48h`, …) and explicit `--since`/`--until`
  bounds (RFC3339 or `YYYY-MM-DD`).
- viper-backed configuration with precedence defaults < config file < env
  (`STING_*`) < flags. A dedicated GitHub PAT (`token` / `STING_TOKEN`) is used,
  kept separate from the ambient `GITHUB_TOKEN`.
- `sting install` / `uninstall` / `install list` to register the MCP server with
  Claude Code, Codex, OpenCode, and Grok, with atomic, format-preserving config
  writes and a `--manual` mode that prints paste-ready snippets.
- `get_commits` is annotated read-only (`readOnlyHint`); the Claude install
  snippet emits a `permissions.allow` block that auto-approves it.

[Unreleased]: https://github.com/skaphos/sting/commits/main
