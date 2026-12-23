package core

// openServeStore: on Linux the secrets are files already.
func openServeStore() error { return nil }

// claimServer: there is no keychain to close on Linux.
func claimServer() {}
