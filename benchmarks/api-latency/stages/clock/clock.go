// Package clock is linked only into the instrumented benchmark binary.
package clock

import (
	"fmt"
	"time"
)

// The fixture sends each account at most once per batch and waits for the
// batch to finish before reusing an ID, including warmup and verification.
var samples [515][6]int64

const (
	DB = iota
	Transform
	Gzip
	RedisWrite
	Total
)

func Start(id int64, stage int) func() {
	start := time.Now()
	return func() { samples[id][stage] += time.Since(start).Nanoseconds() }
}
func Reset(id int64) { samples[id] = [6]int64{} }
func Header(id int64) string {
	s := samples[id]
	return fmt.Sprintf("%d,%d,%d,%d,%d,0,0,0", s[DB], s[Transform], s[Gzip], s[RedisWrite], s[Total])
}
