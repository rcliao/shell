package memory

import (
	"fmt"
	"math/rand/v2"
	"time"
)

// newKey returns "<prefix>-<unix ms>-<random>". Ghost treats a second Put on a
// key as a new version of the same memory, so with the time alone, two
// memories stored in the same millisecond became one and the first was lost.
// The suffix is random, not a counter, because the daemon, its tool server and
// the CLI write to the same store.
func newKey(prefix string) string {
	return fmt.Sprintf("%s-%d-%08x", prefix, time.Now().UnixMilli(), rand.Uint32())
}
