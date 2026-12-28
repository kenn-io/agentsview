//go:build !linux

package syncutil

// Windows and kqueue use one handle per watched directory; macOS FSEvents ignores this budget.
const RecursiveWatchBudget = 8192
