//go:build darwin && cgo

package toolworker

/*
#include <unistd.h>
*/
import "C"

func exitToolWorker(code int) { C._exit(C.int(code)) }
