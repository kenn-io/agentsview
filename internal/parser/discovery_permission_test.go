package parser

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
)

func TestIsPermissionError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "generic", err: errors.New("corrupt database"), want: false},
		{name: "os ErrPermission", err: fmt.Errorf("open: %w", os.ErrPermission), want: true},
		{name: "path error EPERM", err: &os.PathError{Op: "open", Path: filepath.Join("root", "x"), Err: syscall.EPERM}, want: true},
		{name: "path error EACCES", err: &os.PathError{Op: "open", Path: filepath.Join("root", "x"), Err: syscall.EACCES}, want: true},
		{
			name: "sqlite EPERM",
			err: fmt.Errorf("listing warp conversations: %w", sqlite3.Error{
				Code:        sqlite3.ErrCantOpen,
				SystemErrno: syscall.EPERM,
			}),
			want: true,
		},
		{
			name: "sqlite EACCES",
			err: fmt.Errorf("listing warp conversations: %w", sqlite3.Error{
				Code:        sqlite3.ErrCantOpen,
				SystemErrno: syscall.EACCES,
			}),
			want: true,
		},
		{
			name: "sqlite corrupt",
			err: fmt.Errorf("listing warp conversations: %w", sqlite3.Error{
				Code: sqlite3.ErrCorrupt,
			}),
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, IsPermissionError(tt.err))
		})
	}
}
