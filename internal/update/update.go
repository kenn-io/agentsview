package update

import (
	"context"
	"fmt"

	"go.kenn.io/kit/selfupdate"
)

type UpdateInfo = selfupdate.Info

func releaseClient() selfupdate.Client {
	return selfupdate.Client{
		Owner:      "kenn-io",
		Repo:       "agentsview",
		BinaryName: "agentsview",
		UserAgent:  "agentsview-update",
		// Check the archive against SHA256SUMS without verifying SHA256SUMS.sig.
		AllowUnsignedChecksums: true,
	}
}

// CheckForUpdate checks if a newer version is available.
func CheckForUpdate(ctx context.Context, currentVersion string, forceCheck bool, cacheDir string) (*UpdateInfo, error) {
	client := releaseClient()
	client.CacheDir = cacheDir
	client.CurrentVersion = currentVersion
	// Always offer the latest release to development builds, even when
	// git describe starts with the latest tag.
	if IsDevBuildVersion(currentVersion) {
		client.CurrentVersion = "dev"
	}
	info, err := client.Check(ctx, selfupdate.CheckOptions{Force: forceCheck})
	if info != nil {
		info.CurrentVersion = currentVersion
	}
	return info, err
}

// PerformUpdate downloads and installs the update.
func PerformUpdate(ctx context.Context, info *UpdateInfo, progressFn func(downloaded, total int64)) error {
	return install(ctx, releaseClient(), info, selfupdate.InstallOptions{Progress: progressFn})
}

func install(ctx context.Context, client selfupdate.Client, info *UpdateInfo, opts selfupdate.InstallOptions) error {
	fmt.Printf("Downloading %s...\n", info.AssetName)
	err := client.Install(ctx, info, opts)
	if opts.Progress != nil {
		fmt.Println()
	}
	if err != nil {
		return err
	}
	fmt.Println("Update complete.")
	return nil
}

func IsDevBuildVersion(v string) bool {
	return selfupdate.IsDevBuildVersion(v)
}

func IsNewer(v1, v2 string) bool {
	return selfupdate.IsNewer(v1, v2)
}

func FormatSize(bytes int64) string {
	return selfupdate.FormatSize(bytes)
}
