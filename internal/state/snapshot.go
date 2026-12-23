package state

// Snapshot is the state of an installation with files, as the import into a shared store takes it.
type Snapshot struct {
	// Documents are the documents Read knows, by name. The vault holds no login.
	Documents map[string][]byte
	// Meter is the meter's document, nil when there is none.
	Meter []byte
	// Runs is every run by id.
	Runs map[string][]byte
	// Logins are the logins by account key.
	Logins map[string]SnapshotLogin
}

// SnapshotLogin is one login of a Snapshot: its body as Login has it, and its refresh token.
type SnapshotLogin struct {
	Body         []byte
	RefreshToken string
}
