# start-project vibemon (02.12.2026)

- Source: govengers/ui @ 9fe8ba1, quick mode, preset neutral. Target `web/` (Vite, `@` -> `src`),
  livewire client `web/src/api` (cmd/generate).
- Copied: 24 pieces and the modules format, session, theme by a closure script that follows
  relative imports (the cards' `uses` alone missed Sheet, Skeleton, Tooltip, Checkbox).
- Header stamp: a `.css` file needs `/* */`, not `//`; Table.phone.css broke the build with `//`.
  The workbook's stage 02 names `//` for "a .ts or .css file": wrong for CSS (groom).
- templates/project assume password login and the product pieces; an OIDC-only app keeps session.ts
  with one redirect provider and a LoginRoute of its own (no LoginForm, no LoginPage recipe).
- The generated types carry Go slices as `T[] | null`; ApiKeyManager's row type wants
  `readonly string[]`, so Keys.vue casts the targets (groom: the generator or the block).
- ApiKeyManager shows revoked keys as active when the list carries them; the API leaves them out.
- Gates: vue-tsc clean, ui-lint clean, 17 browser checks (`just dashboard-e2e`).
