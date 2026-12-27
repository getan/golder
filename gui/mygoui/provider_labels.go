package mygoui

import "github.com/getan/golder/internal/provider"

// displayProviderOptions keeps the stored provider IDs separate from labels.
func displayProviderOptions(names []string) []string {
	labels := make([]string, len(names))
	for i, name := range names {
		labels[i] = provider.DisplayProviderName(name)
	}
	return labels
}
