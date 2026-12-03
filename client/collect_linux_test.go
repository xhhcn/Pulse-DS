package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// Linux-only parts of the hardware collection (hardware_linux.go).

// Hardware: a Proxmox host's zvols, Ceph and NBD mappings are not its disks.
func TestNotThisMachinesDisk(t *testing.T) {
	for _, n := range []string{"zd0", "zd16", "rbd0", "nbd3", "loop7", "sr0", "zram0", "ram1", "drbd1"} {
		if !notThisMachinesDisk(n) {
			t.Errorf("%s is not a disk of this machine", n)
		}
	}
	for _, n := range []string{"sda", "sdab", "nvme0n1", "vda", "xvda", "mmcblk0", "hda"} {
		if notThisMachinesDisk(n) {
			t.Errorf("%s is a disk", n)
		}
	}
}

func TestGuestVolume(t *testing.T) {
	for _, c := range [][2]string{{"rpool/data/subvol-101-disk-0", "/rpool/data/subvol-101-disk-0"}, {"tank/ct/basevol-900-disk-1", "/tank/ct/basevol-900-disk-1"}, {"/dev/mapper/pve-vm--102--disk--0", "/var/lib/lxc/102/rootfs"}} {
		if !guestVolume(c[0], c[1]) {
			t.Errorf("%v holds a guest", c)
		}
	}
	for _, c := range [][2]string{{"rpool/ROOT/pve-1", "/"}, {"rpool/data", "/rpool/data"}, {"rpool/var-lib-vz", "/var/lib/vz"}, {"/dev/sda1", "/boot/efi"}} {
		if guestVolume(c[0], c[1]) {
			t.Errorf("%v is the host's", c)
		}
	}
}

// A host leaves out its containers' ZFS subvolumes; a container keeps its
// own, its root among them (Proxmox CT on ZFS storage).
func TestCollectFilesystemsGuestKeepsItsVolumes(t *testing.T) {
	dir := t.TempDir()
	root, data := filepath.Join(dir, "root"), filepath.Join(dir, "data")
	for _, d := range []string{root, data} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mounts := filepath.Join(dir, "mounts")
	fixture := fmt.Sprintf("rpool/data/subvol-101-disk-0 %s zfs rw,xattr,posixacl 0 0\nrpool/data/subvol-101-disk-1 %s zfs rw 0 0\nproc /proc proc rw 0 0\n", root, data)
	if err := os.WriteFile(mounts, []byte(fixture), 0o644); err != nil {
		t.Fatal(err)
	}
	orig := procMountsPath
	t.Cleanup(func() { procMountsPath = orig })
	procMountsPath = mounts
	if got := collectFilesystems(false); len(got) != 0 {
		t.Fatalf("host lists its guests' volumes: %+v", got)
	}
	got := collectFilesystems(true)
	if len(got) != 2 || got[0].Mount != data || got[1].Mount != root || got[1].FSType != "zfs" || got[1].TotalBytes == 0 {
		t.Fatalf("guest's own volumes: %+v", got)
	}
}
