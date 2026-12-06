package main

import (
	"bufio"
	"io"
	"os"
	"regexp"
	"strings"
)

// Where a Linux host names its release; tests point them elsewhere.
var (
	osReleasePath  = "/etc/os-release"
	dpkgStatusPath = "/var/lib/dpkg/status"
)

// releaseRe: a release as a system's name carries it: up to four numbers,
// the first of at most four digits ("12", "24.04", "9.5", "3.20.3",
// "2024.4"). A snapshot date ("20241201") or a build number is not one.
var releaseRe = regexp.MustCompile(`^\d{1,4}(?:\.\d{1,6}){0,3}$`)

// rollingReleases: distributions with no release to give. Gentoo's
// VERSION_ID is its base layout's version, not a release.
var rollingReleases = map[string]bool{
	"Arch Linux": true, "Manjaro": true, "EndeavourOS": true, "Garuda Linux": true,
	"Gentoo": true, "Void Linux": true,
}

// withRelease: a system's name with its release ("Debian 12", "Ubuntu 24.04",
// "Proxmox VE 8.3.0"), as the macOS name carries its version; the name
// alone when there is none.
func withRelease(name, release string) string {
	if release == "" {
		return name
	}
	return name + " " + release
}

// linuxRelease: the release a Linux host runs. For a Proxmox product, the
// version of its own package (its os-release describes the Debian under
// it); otherwise os-release's VERSION_ID. "" for a rolling distribution and
// for anything missing or odd.
func linuxRelease(name string) string {
	switch name {
	case "Proxmox VE":
		return dpkgVersion(dpkgStatusPath, "pve-manager")
	case "Proxmox Backup Server":
		return dpkgVersion(dpkgStatusPath, "proxmox-backup-server")
	}
	if rollingReleases[name] {
		return ""
	}
	data, err := os.ReadFile(osReleasePath)
	if err != nil {
		return ""
	}
	return osReleaseVersion(string(data))
}

// osReleaseVersion: VERSION_ID from an os-release file, unquoted, when it is
// a plain release.
func osReleaseVersion(content string) string {
	for _, line := range strings.Split(content, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.TrimSpace(k) != "VERSION_ID" {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		if releaseRe.MatchString(v) {
			return v
		}
		return ""
	}
	return ""
}

// dpkgVersion: the upstream version of an installed package as dpkg's
// database records it ("8.3.0" for pve-manager 8.3.0, "3.3.2" for
// proxmox-backup-server 3.3.2-1); "" when the package is not installed or
// its version is not a plain release. A file read: nothing is run.
func dpkgVersion(path, pkg string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(io.LimitReader(f, 64<<20))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	var name, status, version string
	// The stanza just read: done once it was the package's.
	end := func() (string, bool) {
		if name != pkg {
			return "", false
		}
		if !strings.HasSuffix(status, " installed") {
			return "", true
		}
		return upstreamVersion(version), true
	}
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			if v, done := end(); done {
				return v
			}
			name, status, version = "", "", ""
			continue
		}
		if k, v, ok := strings.Cut(line, ":"); ok && !strings.HasPrefix(line, " ") {
			switch k {
			case "Package":
				name = strings.TrimSpace(v)
			case "Status":
				status = strings.TrimSpace(v)
			case "Version":
				version = strings.TrimSpace(v)
			}
		}
	}
	// The last stanza need not end with a blank line.
	v, _ := end()
	return v
}

// upstreamVersion: a Debian version without its epoch and revision
// ("1:2.3-4" → "2.3"), when what is left is a plain release.
func upstreamVersion(v string) string {
	if i := strings.IndexByte(v, ':'); i >= 0 {
		v = v[i+1:]
	}
	if i := strings.IndexAny(v, "-~+"); i >= 0 {
		v = v[:i]
	}
	if releaseRe.MatchString(v) {
		return v
	}
	return ""
}

// windowsName: the product as Windows names it, without the vendor
// ("Microsoft Windows Server 2022 Datacenter" → "Windows Server 2022
// Datacenter"); "Windows" for anything else.
func windowsName(platform string) string {
	p := strings.Join(strings.Fields(strings.TrimPrefix(strings.TrimSpace(platform), "Microsoft ")), " ")
	if !strings.HasPrefix(p, "Windows") || len(p) > 64 {
		return "Windows"
	}
	return p
}
