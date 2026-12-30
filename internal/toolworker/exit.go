package toolworker

// Exit leaves a one-shot tool-worker after Serve has returned. Darwin uses
// _exit(2) to bypass libc atexit handlers that can deadlock in CoreAnalytics /
// os_log during process teardown. Other platforms keep the normal Go exit.
func Exit(code int) { exitToolWorker(code) }
