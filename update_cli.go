package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/navyran/gopm/internal/guardian"
	"github.com/urfave/cli"
)

func actionUpdateSelf(c *cli.Context) error {
	if err := updateSelf(c.String("channel"), c.Bool("check"), c.Bool("yes"), c.Bool("allow-unversioned")); err != nil {
		fmt.Fprintln(os.Stderr, "Update failed:", err)
		return err
	}
	return nil
}

func updateSelf(channel string, checkOnly, confirmed, allowUnversioned bool) error {
	if channel != "stable" && channel != "dev" {
		return errors.New("update channel must be stable or dev")
	}
	var target string
	var original os.FileInfo
	if !checkOnly {
		var err error
		target, err = os.Executable()
		if err != nil {
			return err
		}
		target, err = filepath.EvalSymlinks(target)
		if err != nil {
			return err
		}
		original, err = os.Stat(target)
		if err != nil {
			return err
		}
		if !original.Mode().IsRegular() {
			return errors.New("gopm executable is not a regular file")
		}
		if err := guardian.VerifyRunningExecutable(target); err != nil {
			return err
		}
	}
	ctx := context.Background()
	client := newUpdateClient()
	releases, err := queryUpdateReleases(ctx, client)
	if err != nil {
		return err
	}
	platform := updatePlatform()
	result := findUpdate(releases, version, channel, platform)
	fmt.Printf("Installed: %s (%s channel, %s)\n", version, channel, platform)
	switch result.Status {
	case "no_release":
		fmt.Println("No releases found on this channel.")
		return nil
	case "no_package":
		fmt.Printf("Release %s has no compatible package with a checksum file.\n", result.LatestVersion)
		return nil
	case "incompatible_release":
		fmt.Printf("Release %s predates guardian and is incompatible with this installation.\n", result.LatestVersion)
		return nil
	case "up_to_date":
		fmt.Printf("No newer release on this channel (latest: %s).\n", result.LatestVersion)
		return nil
	case "unknown_version":
		fmt.Printf("Release %s is available at %s\n", result.LatestVersion, result.ReleaseURL)
		if checkOnly {
			fmt.Println("Update eligibility is unknown because the installed build does not carry a release version.")
			return nil
		}
		if !allowUnversioned {
			return errors.New("this build does not carry a comparable release version; pass --allow-unversioned to install the selected release anyway")
		}
		fmt.Println("The installed build has no comparable release version. Installing the selected release as requested.")
	}
	fmt.Printf("Update available: %s (%s)\n%s\n", result.LatestVersion, result.Asset, result.ReleaseURL)
	if checkOnly {
		return nil
	}
	info, err := os.Stat(activeConfigPath)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("set --conf to the existing configuration file used by the instance")
	}
	if !confirmed && !askForConfirmation("Have all instances using this executable been stopped? Install the update [y/N]? ", false) {
		return nil
	}
	backup, err := installUpdate(ctx, client, result, activeConfigPath, target, original, verifyUpdateVersion)
	if backup != "" {
		fmt.Printf("Previous executable: %s\n", backup)
	}
	if err != nil {
		return err
	}
	fmt.Printf("Installed %s. Start gopm again when ready.\n", result.LatestVersion)
	return nil
}
