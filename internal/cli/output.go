package cli

import (
	"bufio"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/timeutil"
	"golang.org/x/term"
)

// ShortID shortens a session ID for a table: the first eight characters, without
// a host prefix.
func ShortID(id string) string {
	if i := strings.LastIndex(id, "~"); i >= 0 {
		id = id[i+1:]
	}
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

// WriteJSON writes v as indented JSON and exits when v cannot be encoded.
func WriteJSON(w io.Writer, v any) {
	enc := jsontext.NewEncoder(w, jsontext.WithIndent("  "))
	if err := json.MarshalEncode(enc, v); err != nil {
		Fatal("encoding json: %v", err)
	}
}

// IsTerminalWriter reports whether w is an interactive terminal, so
// the carriage-return progress ticker never spams piped output or CI
// logs.
func IsTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

// Confirm asks a yes or no question and defaults to no.
func Confirm(r io.Reader, w io.Writer, msg string) bool {
	return ConfirmScanned(bufio.NewScanner(r), w, msg)
}

// ConfirmScanned is Confirm for input that the caller already scans.
func ConfirmScanned(scanner *bufio.Scanner, w io.Writer, msg string) bool {
	fmt.Fprintf(w, "%s [y/N] ", msg)
	scanner.Scan()
	ans := strings.ToLower(strings.TrimSpace(scanner.Text()))
	return ans == "y" || ans == "yes"
}

// ErrWriter wraps an io.Writer and remembers the first write error.
// Subsequent writes become no-ops so the rest of the formatter can run
// to completion without re-checking err on every Fprintf, and table
// writes propagate failures the same way.
type ErrWriter struct {
	W   io.Writer
	Err error
}

func (e *ErrWriter) Write(p []byte) (int, error) {
	if e.Err != nil {
		return 0, e.Err
	}
	n, err := e.W.Write(p)
	if err != nil {
		e.Err = err
	}
	return n, err
}

// KVInt is a sortable (key, int) pair used when ordering maps for
// deterministic, human-friendly output (largest first, ties broken
// alphabetically).
type KVInt struct {
	Key string
	Val int
}

// SortedIntMap returns the entries of m, largest value first.
func SortedIntMap(m map[string]int) []KVInt {
	out := make([]KVInt, 0, len(m))
	for k, v := range m {
		out = append(out, KVInt{k, v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Val != out[j].Val {
			return out[i].Val > out[j].Val
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// LocalTimezone returns the IANA name of the system's local timezone.
func LocalTimezone() string {
	return timeutil.LocalTimezoneOrUTC()
}

// FormatCost formats a dollar amount with two decimal places,
// matching conventional currency display. Non-zero values
// under half a cent would otherwise round to "$0.00" and
// read as "free", so they render as "<$0.01" instead.
func FormatCost(v money.Money) string {
	return money.FormatUSD(v, money.DisplayCents)
}

// WriteJSONLine writes value as one line of JSON.
func WriteJSONLine(w io.Writer, value any) error {
	if err := json.MarshalWrite(w, value); err != nil {
		return err
	}
	_, err := fmt.Fprintln(w)
	return err
}
