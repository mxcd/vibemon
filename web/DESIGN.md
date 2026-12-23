# Design contract

The one look of the vibemon dashboard. Every page is built against this file; `ui-lint` enforces the
mechanical part. Changing it is a decision, recorded below with a date.

## Direction

- Product: the dashboard of a shared vibemon server: who may use which Claude and Codex accounts, how
  full their windows are, and the keys that send through them.
- Tone: an instrument panel: quiet, dense, numbers first.
- Three adjectives: calm, dense, precise
- The user must never feel: unsure which account a request will use, or whether a secret was kept.

## Preset and tokens

- Preset: `neutral` (from govengers/ui @ 9fe8ba1), file `src/ui/presets/neutral.css`
- Themes: light and dark, following the system
- Density: comfortable
- Token overrides: none; one local addition, `--ui-series-1` to `-6` in `tokens.css` (data series)
- Fonts: system stack (`--ui-font-sans`); self-hosted font: none

## Page recipes in use

| Recipe | Pages |
|--------|-------|
| LoginPage (block LoginForm, `layout="sso"`: the IdP first, local users' password behind a link) | auth.login |
| Dashboard | overview |
| ListPage (Table in a Card, no SearchTable: the lists are short and read whole) | users, audit |
| SettingsPage (cards per account) | accounts |
| SettingsPage (cards per named pool) | pools |
| block ApiKeyManager | keys |

## Rules

1. A new page picks a recipe above or gets an exception below before it is built.
2. No component outside `src/ui/`. Need one: `ui-copy` from govengers/ui first; otherwise write
   it in `src/ui/<Name>/` in the same style and add it to `src/ui/INDEX.md`.
3. No colour, length or font that is not a token. `just web-check` runs ui-lint.
4. One primary action per page, in the `PageHeader`. `danger` only for destructive actions.
5. Every page root carries `data-page`, every mutating button `data-action`, every field `name`.
6. Agent drive mode: none of the submits may run unattended.
7. Dates and times are German (`src/dates.ts`), whatever the browser's language.

## Exceptions

| Page | Closest recipe | Why | Date |
|------|----------------|-----|------|
| overview | Dashboard | the rundown charts are drawn from the server's geometry (`src/ui/RundownChart`), as the loopback dashboard draws them | 02.12.2026 |
| overview | Dashboard | the pool chart (`src/ui/PoolChart`) stacks every account's headroom, also from the server's geometry | 04.12.2026 |

## Decisions

| Date | What changed | Why |
|------|--------------|-----|
| 02.12.2026 | created by ui-start (--quick) | |
| 02.12.2026 | one `src/messages.ts` for the app's strings instead of one per page folder | five small pages; split when a page grows |
| 02.12.2026 | the build is committed into `internal/web/dist` | `go build` and CI need no bun |
| 04.12.2026 | `--ui-series-1` to `-6` added to `tokens.css` | the pool chart stacks one band per account; the state colours mean good and bad and cannot tell accounts apart |
| 19.12.2026 | sign-in through the LoginForm block, the password form behind "Sign in with a password"; "Password" in the shell's actions for local users | local users (no IdP account) sign in with a username and password; most users still come through the IdP |
