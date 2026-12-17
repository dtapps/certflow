//go:build !darwin

package main

func enableAutostartFallback() error {
	return errAutostartFallbackUnsupported
}

func disableAutostartFallback() error {
	return errAutostartFallbackUnsupported
}

func autostartFallbackEnabled() bool {
	return false
}
