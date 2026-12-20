//go:build !windows

package tray

// Run is a no-op on non-Windows platforms; the service still runs headless.
func Run(cb Callbacks) {
	if cb.Exit != nil {
		cb.Exit()
	}
}
