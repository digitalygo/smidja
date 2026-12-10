//go:build !linux && !darwin

package planaccount

var platformOpsImpl platformFileBackend
