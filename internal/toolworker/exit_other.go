//go:build !darwin

package toolworker

import "os"

func exitToolWorker(code int) { os.Exit(code) }
