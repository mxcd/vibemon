//go:build !replicatest

package core

// replicaTest is set by the build tag replicatest, for test binaries that start real processes.
const replicaTest = false
