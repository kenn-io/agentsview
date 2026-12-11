package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/chromehost"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/web"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/safefileio"
)

const chromeNativeHost = chromehost.NativeHost

func newChromeCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "chrome", Short: "Set up browser Sync in Chrome", GroupID: groupData}
	cmd.Long = "Set up the Chrome native-host integration used by browser Sync. " +
		"Then import conversations with import --type <platform> --sync (" + browserSyncNames() + ")."
	cmd.AddCommand(&cobra.Command{Use: "setup", Short: "Install the Chrome native host", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := config.LoadMinimalFor(config.ScopeLocal)
		if err != nil {
			return err
		}
		folder, err := setupInstalledChrome(cfg.DataDir)
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Open chrome://extensions, enable Developer mode, and Load unpacked:\n%s\n\nIf AgentsView is already running, restart it so Chrome can connect.\n", folder)
		return nil
	}})
	return cmd
}

// chromeSetupServing runs setup, then starts the Chrome host on the running
// server so Chrome can connect without a restart.
func chromeSetupServing(ctx context.Context, dataDir string, srv func() *server.Server, setup func(string) (string, error)) func() (string, error) {
	return func() (string, error) {
		folder, err := setup(dataDir)
		if err != nil {
			return "", err
		}
		return folder, startChromeHost(ctx, dataDir, srv())
	}
}

func newChromeHostCommand() *cobra.Command {
	var socket string
	cmd := &cobra.Command{Use: "chrome-host", Hidden: true, RunE: func(cmd *cobra.Command, _ []string) error {
		return relayChromeHost(cmd.Context(), socket, os.Stdin, os.Stdout)
	}}
	cmd.Flags().StringVar(&socket, "socket", "", "Private server socket")
	_ = cmd.MarkFlagRequired("socket")
	return cmd
}

func relayChromeHost(ctx context.Context, socket string, input io.Reader, output io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	frames := make(chan []byte)
	inputErr := make(chan error, 1)
	go func() {
		for {
			frame, err := chromehost.ReadFrame(input)
			if err != nil {
				inputErr <- err
				cancel()
				return
			}
			select {
			case frames <- frame:
			case <-ctx.Done():
				return
			}
		}
	}()
	for ctx.Err() == nil {
		var conn net.Conn
		err := safefileio.ValidatePrivateDir(filepath.Dir(socket))
		if errors.Is(err, os.ErrNotExist) {
			goto retry
		}
		if err != nil {
			err = fmt.Errorf("refusing chrome host socket: %w", err)
			fmt.Fprintln(os.Stderr, err)
			return err
		}
		conn, err = (&net.Dialer{}).DialContext(ctx, "unix", socket)
		if err == nil {
			var reader io.Reader = conn
			if runtime.GOOS == "windows" {
				reader = chromeHostSocketReader{conn}
			}
			disconnected := make(chan error, 1)
			go func() {
				for {
					frame, err := chromehost.ReadFrame(reader)
					if err == nil {
						err = chromehost.WriteFrame(output, frame)
					}
					if err != nil {
						disconnected <- err
						return
					}
				}
			}()
		connected:
			for {
				select {
				case <-ctx.Done():
					break connected
				case <-disconnected:
					_ = conn.Close()
					goto retry
				case frame := <-frames:
					if err := chromehost.WriteFrame(conn, frame); err != nil {
						break connected
					}
				}
			}
			_ = conn.Close()
			<-disconnected
		}
	retry:
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
	select {
	case err := <-inputErr:
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	default:
		return ctx.Err()
	}
}

type chromeHostSocketReader struct{ net.Conn }

func (r chromeHostSocketReader) Read(p []byte) (int, error) {
	for {
		// Windows AF_UNIX can miss an early peer close until a pending read is cancelled.
		if err := r.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			return 0, err
		}
		n, err := r.Conn.Read(p)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

// publishChromeExtension swaps the staged extension in tmp/new into folder.
// If the swap fails, the previous release is moved back; if that also fails,
// it stays in tmp/old and the error names it. Once the swap succeeds, a failed
// delete of tmp leaves only a hidden scratch folder, so setup goes on.
func publishChromeExtension(tmp, folder string) error {
	backup := filepath.Join(tmp, "old")
	moved := true
	if err := atomicfile.Replace(folder, backup); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			_ = os.RemoveAll(tmp)
			if linkErr, ok := errors.AsType[*os.LinkError](err); ok {
				err = linkErr.Err
			}
			return fmt.Errorf("replace extension %s: %w", folder, err)
		}
		moved = false
	}
	if err := atomicfile.Replace(filepath.Join(tmp, "new"), folder); err != nil {
		if moved {
			if restoreErr := atomicfile.Replace(backup, folder); restoreErr != nil {
				return fmt.Errorf("%w; restoring the previous extension failed: %w; it is kept in %s", err, restoreErr, backup)
			}
		}
		_ = os.RemoveAll(tmp)
		return err
	}
	_ = os.RemoveAll(tmp)
	return nil
}

// setupInstalledChrome writes Chrome's files for this executable and its
// bundled extension, and returns the extension folder.
func setupInstalledChrome(dataDir string) (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	assets, err := web.Assets()
	if err != nil {
		return "", err
	}
	return setupChrome(dataDir, home, executable, assets, registerChromeHost)
}

func setupChrome(dataDir, home, executable string, assets fs.FS, register func(string) error) (string, error) {
	executable, err := filepath.Abs(executable)
	if err != nil {
		return "", err
	}
	if appimage := os.Getenv("APPIMAGE"); appimage != "" {
		if appdir, err := filepath.EvalSymlinks(os.Getenv("APPDIR")); err == nil && pathWithinRoot(executable, appdir) {
			executable = appimage
		}
	}
	if _, err := os.Stat(executable); err != nil {
		return "", errors.New("AgentsView is running from a program that no longer exists. Quit it, stop the background server (`agentsview serve stop`, or restart your computer), and open it from where it is now.")
	}
	manifest, err := fs.ReadFile(assets, "chrome-extension/manifest.json")
	if err != nil {
		return "", fmt.Errorf("extension assets: %w; build the frontend first", err)
	}
	var extension struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(manifest, &extension); err != nil {
		return "", err
	}
	key, err := base64.StdEncoding.DecodeString(extension.Key)
	if err != nil || len(key) == 0 {
		return "", errors.New("extension public key missing or invalid")
	}
	digest := sha256.Sum256(key)
	var id strings.Builder
	for _, b := range digest[:16] {
		id.WriteByte('a' + (b >> 4))
		id.WriteByte('a' + (b & 15))
	}
	dir, err := filepath.Abs(filepath.Join(dataDir, "chrome"))
	if err != nil {
		return "", err
	}
	if err := safefileio.EnsurePrivateDir(dir); err != nil {
		return "", err
	}
	folder := filepath.Join(dir, "extension")
	tmp, err := os.MkdirTemp(dir, ".extension-")
	if err != nil {
		return "", err
	}
	if err := fs.WalkDir(assets, "chrome-extension", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative := strings.TrimPrefix(path, "chrome-extension/")
		if path == "chrome-extension" {
			relative = ""
		}
		target := filepath.Join(tmp, "new", relative)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		data, err := fs.ReadFile(assets, path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	}); err != nil {
		_ = os.RemoveAll(tmp)
		return "", fmt.Errorf("extension assets: %w; build the frontend first", err)
	}
	if err := publishChromeExtension(tmp, folder); err != nil {
		return "", err
	}

	socket, err := chromehost.SocketPath(dataDir)
	if err != nil {
		return "", err
	}
	launcher := chromehost.LauncherPath(filepath.Dir(dir))
	command := chromehost.BuildLauncher(executable, socket, runtime.GOOS)
	if err := atomicfile.WriteFile(launcher, []byte(command), atomicfile.WithPerm(0o700)); err != nil {
		return "", err
	}
	body, err := json.Marshal(map[string]any{"name": chromeNativeHost, "description": "AgentsView Browser Sync", "path": launcher, "type": "stdio", "allowed_origins": []string{"chrome-extension://" + id.String() + "/"}})
	if err != nil {
		return "", err
	}
	path := chromehost.ManifestPath(filepath.Dir(dir), home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := atomicfile.WriteFile(path, body, atomicfile.WithPerm(0o600)); err != nil {
		return "", err
	}
	if err := register(path); err != nil {
		return "", err
	}
	return folder, nil
}

// warnStaleChromeLauncher logs when chrome setup wrote a launcher that relays
// to a different socket than this server listens on, such as the
// ~/av-chrome-<hash> fallback that earlier builds used.
func warnStaleChromeLauncher(dataDir, socket string) {
	path := chromehost.LauncherPath(dataDir)
	launcher, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		log.Printf("Chrome host launcher: %v", err)
		return
	}
	if !chromehost.LauncherTargets(string(launcher), socket, runtime.GOOS) {
		log.Printf("Chrome sync will not connect: %s points to a different socket than %s. Run `agentsview source chrome setup`, then reload the extension at chrome://extensions", path, socket)
	}
	if program := chromehost.MissingLauncherProgram(string(launcher)); program != "" {
		log.Printf("Chrome launcher %s points to %s, which no longer exists. If Chrome sync won't connect, run `agentsview source chrome setup`, or click Set up Chrome in Import conversations, from the install you want to keep.", path, program)
	}
}
