//go:build !linux

package diagnostics

func openFDCount() *int {
	return nil
}
