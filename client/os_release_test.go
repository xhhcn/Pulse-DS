package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOSReleaseVersion(t *testing.T) {
	for _, c := range []struct{ name, content, want string }{
		{"debian", "PRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\nNAME=\"Debian GNU/Linux\"\nVERSION_ID=\"12\"\nVERSION=\"12 (bookworm)\"\nID=debian\n", "12"},
		{"ubuntu", "NAME=\"Ubuntu\"\nVERSION=\"24.04.1 LTS (Noble Numbat)\"\nVERSION_ID=\"24.04\"\n", "24.04"},
		{"alpine, unquoted", "NAME=\"Alpine Linux\"\nID=alpine\nVERSION_ID=3.20.3\n", "3.20.3"},
		{"single quotes, CRLF", "NAME='Oracle Linux Server'\r\nVERSION_ID='8.10'\r\n", "8.10"},
		{"kali", "VERSION_ID=\"2024.4\"\n", "2024.4"},
		{"debian sid has none", "PRETTY_NAME=\"Debian GNU/Linux trixie/sid\"\nNAME=\"Debian GNU/Linux\"\n", ""},
		{"a snapshot date", "NAME=\"openSUSE Tumbleweed\"\nVERSION_ID=\"20241201\"\n", ""},
		{"a build number", "NAME=\"Clear Linux OS\"\nVERSION_ID=41940\n", ""},
		{"a pre-release", "VERSION_ID=3.21.0_alpha20240807\n", ""},
		{"not a release", "VERSION_ID=\"12; reboot\"\n", ""},
		{"a longer key", "VERSION_ID_LIKE=\"7\"\nVERSION_ID=\"9.5\"\n", "9.5"},
	} {
		if got := osReleaseVersion(c.content); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

const dpkgStatusFixture = `Package: libc6
Status: install ok installed
Version: 2.36-9+deb12u9
Description: GNU C Library: Shared libraries
 Version: 9.9.9 is a line of the description, not a field.

Package: proxmox-backup-server
Status: install ok installed
Version: 3.3.2-1

Package: pve-manager
Status: install ok installed
Priority: optional
Version: 8.3.0
Depends: apt (>= 1.5~), libc6

Package: pve-old
Status: deinstall ok config-files
Version: 7.4-3

Package: epoch
Status: hold ok installed
Version: 1:2.3-4`

func TestDpkgVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status")
	if err := os.WriteFile(path, []byte(dpkgStatusFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	for pkg, want := range map[string]string{
		"pve-manager":           "8.3.0",
		"proxmox-backup-server": "3.3.2",
		"libc6":                 "2.36",
		"pve-old":               "", // removed, its configuration kept
		"epoch":                 "2.3",
		"absent":                "",
	} {
		if got := dpkgVersion(path, pkg); got != want {
			t.Errorf("%s: %q, want %q", pkg, got, want)
		}
	}
	if got := dpkgVersion(filepath.Join(t.TempDir(), "none"), "pve-manager"); got != "" {
		t.Errorf("no database: %q", got)
	}
}

// The name a Linux host reports: the distribution's release from
// os-release, a Proxmox product's from its own package, none for a rolling
// distribution.
func TestLinuxRelease(t *testing.T) {
	dir := t.TempDir()
	origRel, origDpkg := osReleasePath, dpkgStatusPath
	t.Cleanup(func() { osReleasePath, dpkgStatusPath = origRel, origDpkg })
	osReleasePath, dpkgStatusPath = filepath.Join(dir, "os-release"), filepath.Join(dir, "status")
	if got := linuxRelease("Debian"); got != "" {
		t.Fatalf("no os-release: %q", got)
	}
	if err := os.WriteFile(osReleasePath, []byte("NAME=\"Debian GNU/Linux\"\nVERSION_ID=\"12\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dpkgStatusPath, []byte(dpkgStatusFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"Debian":                "Debian 12",
		"Proxmox VE":            "Proxmox VE 8.3.0",
		"Proxmox Backup Server": "Proxmox Backup Server 3.3.2",
		"Arch Linux":            "Arch Linux",
		"Gentoo":                "Gentoo",
	} {
		if got := withRelease(name, linuxRelease(name)); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

func TestWindowsName(t *testing.T) {
	for in, want := range map[string]string{
		"Microsoft Windows Server 2022 Datacenter":     "Windows Server 2022 Datacenter",
		"Microsoft Windows 11 Pro":                     "Windows 11 Pro",
		" Microsoft  Windows 10 Enterprise LTSC 2021 ": "Windows 10 Enterprise LTSC 2021",
		"":        "Windows",
		"ReactOS": "Windows",
		"Microsoft Windows " + strings.Repeat("x", 80): "Windows",
	} {
		if got := windowsName(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
