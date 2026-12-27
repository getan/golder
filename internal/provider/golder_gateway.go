package provider

import (
	"net/http"
	"strings"
	"sync/atomic"
)

// GolderGatewayProvider is the stable configuration and command identifier.
const GolderGatewayProvider = "golder-gateway"

// GolderClientHeader is a public protocol marker, not an authentication secret
// or proof that the request came from an unmodified client.
const GolderClientHeader = "X-Golder-Client"

var golderClientVersion atomic.Pointer[string]

// SetGolderClientVersion supplies the actual CLI/GUI build version. Invalid or
// absent values fall back to dev and are never used to construct raw headers.
func SetGolderClientVersion(version string) {
	version = strings.TrimSpace(version)
	if !printableGolderClientVersion(version) {
		version = "dev"
	}
	golderClientVersion.Store(&version)
}

func printableGolderClientVersion(version string) bool {
	if len(version) == 0 || len(version) > 128 {
		return false
	}
	for i := 0; i < len(version); i++ {
		if version[i] < 0x20 || version[i] > 0x7e {
			return false
		}
	}
	return true
}

// GolderClientHeaderValue returns a marker only for the Golder Gateway provider.
func GolderClientHeaderValue(providerName string) string {
	if !strings.EqualFold(strings.TrimSpace(providerName), GolderGatewayProvider) {
		return ""
	}
	version := "dev"
	if saved := golderClientVersion.Load(); saved != nil {
		version = *saved
	}
	return "golder-gateway/1; version=" + version
}

func applyGolderClientHeader(headers http.Header, providerName string) {
	if value := GolderClientHeaderValue(providerName); value != "" {
		headers.Set(GolderClientHeader, value)
	}
}
