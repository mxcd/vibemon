// The dashboard's own words (English; dates and numbers German, dates.ts). The ui.* keys come from
// govengers/ui's messages and are merged in main.ts.
export const appMessages = {
  en: {
    app: {
      title: 'vibemon',
      nav: { overview: 'Overview', accounts: 'Accounts', keys: 'API keys', users: 'Users', audit: 'Audit log' },
      signIn: 'Sign in',
      signInIntro: 'Sign in with your company account, or with the username and password an admin gave you, to see the pool, add your accounts and issue API keys.',
      signedOut: 'You are signed out.',
      loginFailed: 'The sign-in did not work. Try again.',
      failed: 'That did not work: {message}',
      refresh: 'Poll now',
      refreshed: 'Polling every account now.',
      overview: { accounts: 'Accounts', rundown: 'Rundown', runs: 'Runs', noAccounts: 'No account you may use yet.', noAccountsHint: 'Add one under Accounts, or ask its owner to share it with you.', noRuns: 'No runs yet.', noCharts: 'No charts yet.', noChartsHint: 'The charts come with the first polls of your accounts.', pool: 'Pool', poolWindow: 'Window of the pool', poolOf: { claude: 'Claude pool', codex: 'Codex pool' }, poolHint: 'What the pool has left, every account stacked and weighted by plan (Ultra 4x Max, a Team tier 1 seat half an Ultra). Ahead of now nothing more is spent, so each reset is a step up.' },
      audit: { done: 'done', refused: 'refused' },
      columns: { account: 'Account', status: 'Status', session: '5h window', weekly: 'Weekly', model: 'Per-model', runs: 'Live runs', reserve: 'Reserve', run: 'Run', lastAt: 'Last request', firstAt: 'First request', usage: 'Tokens', cost: 'Cost', user: 'User', email: 'Email', name: 'Name', role: 'Role', active: 'Active', lastLogin: 'Last sign-in', at: 'When', actor: 'Who', action: 'Action', result: 'Answer', owner: 'Owner', sharedWith: 'Shared with' },
      status: { ok: 'ok', reauth: 'needs a login', benched: 'benched', error: 'error', tokenOnly: 'token' },
      accounts: {
        add: 'Add account', kind: 'Kind', method: 'How it comes in', credential: 'Credential', email: 'Email', name: 'Name', budget: 'Budget (US dollars a month, 0 for none)',
        methods: { login: 'Login (.credentials.json or auth.json)', token: 'Setup-token (claude setup-token)', key: 'API key' },
        credentialHint: 'Pasted once, stored in the server\'s vault, never shown again.',
        remove: 'Remove', removeTitle: 'Remove this account?', removeText: 'vibemon forgets the account and its shares. Its login is not logged out.',
        reserve: 'Reserve (%)', reserveMin: 'Runs down to (%)', reserveMinHint: 'Once a window reaches the reserve, the pool may use it up to this by the reset. The reserve to keep it whole.', saveReserve: 'Save', share: 'Share', shareWith: 'Share with', unshare: 'Take back', owned: 'yours', admins: 'admins', ownedBy: 'owner {name}',
        manageable: 'Accounts you manage', order: 'Order', orderHint: 'The order accounts are tried in; auto balances by pace. Admins only.',
        up: 'Move up', down: 'Move down', addAuto: 'Add auto', saveOrder: 'Save order', added: 'Account added.', removed: 'Account removed.', saved: 'Saved.',
      },
      keys: { intro: 'Keys act as you, capped by their scopes: read sees the pool, write changes accounts and shares, inference sends model requests through the pool, lease mints run tokens for an agent factory.', read: 'read', write: 'write', inference: 'inference', lease: 'lease', readHint: 'Usage, sessions, history, account status', writeHint: 'Accounts, settings, sharing', inferenceHint: 'Send Claude and Codex requests through the pool', leaseHint: 'Mint, extend and revoke lease tokens and read their usage, nothing else' },
      users: {
        admin: 'admin', user: 'user', makeAdmin: 'Make admin', makeUser: 'Make user',
        createLocal: 'New local user', createLocalHint: 'A local user signs in with a username and a password instead of through single sign-on. vibemon generates the password and shows it once.',
        create: 'Create', username: 'Username', usernameHint: 'Up to 64 of a-z, 0-9, ".", "_" and "-". They sign in with it.',
        local: 'local: {username}', localHint: 'Signs in with a username and a password',
        resetPassword: 'Reset password', resetTitle: 'Reset the password of {name}?', resetText: 'vibemon generates a new password and shows it once. Their sessions end; their API keys keep working.',
        passwordTitle: 'Password of {username}', password: 'Password', passwordOnce: 'Shown once. Hand it to the user; they change it under "Password" after signing in.',
      },
      password: {
        change: 'Password', title: 'Change your password', current: 'Current password', next: 'New password', nextHint: 'At least 12 characters.',
        save: 'Change password', changed: 'Password changed. Sign in with the new one.',
      },
      clientSetup: 'Client setup',
      clientSetupText: 'Point Claude Code at this server with a key that has the inference scope:',
    },
  },
}
