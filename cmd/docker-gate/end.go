// end.go: the end of a task's containers, by the record alone.

package main

import "time"

// End ends "serve" first, stops (grace, all at once) and removes the task's
// containers, removes its networks, then D and R; volumes and images stay. It
// works without a running "serve" or D. It answers an EndAnswer after limit at
// the latest, with what is left; R stays then.
func End(record string, grace, limit time.Duration) (any, error) { panic("not built") }
