//go:build linux

package syncutil

import "math"

// Inotify watches use no file descriptor; AddRecursive polls at the kernel's max_user_watches limit.
const RecursiveWatchBudget = math.MaxInt
