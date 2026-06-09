package main

// Exit codes. On the success path the process is replaced via exec and the
// command's own status propagates; these codes apply only when claustrum itself
// decides not to (or cannot) run the command.
const (
	exitUsage      = 2   // bad flags or arguments; command NOT run
	exitNoLandlock = 3   // Landlock unavailable or below --abi-min; command NOT run
	exitExecFail   = 126 // command found but could not be executed
	exitNotFound   = 127 // command not found on PATH
)
