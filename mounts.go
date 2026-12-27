package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// stagedMount is the node-wide ("global") mount of one CSI volume.
type stagedMount struct {
	Hash string // sha256 of the volume handle: the directory name the kubelet uses
	Dev  string // major:minor of the block device
	Dead bool   // the block device no longer exists, the mount can never work again
}

// volumeHash is the directory name of a volume below the driver's plugin directory.
func volumeHash(handle string) string {
	sum := sha256.Sum256([]byte(handle))
	return hex.EncodeToString(sum[:])
}

// parseMounts returns the staged volumes below pluginDir. mountinfo is read from the kernel, no file system is
// touched: a dead or hanging volume cannot block the program.
func parseMounts(r io.Reader, pluginDir string) ([]stagedMount, error) {
	prefix := strings.TrimSuffix(pluginDir, "/") + "/"
	seen := map[string]bool{}
	var out []stagedMount
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 5 || !strings.HasPrefix(f[4], prefix) {
			continue
		}
		hash, last, ok := strings.Cut(strings.TrimPrefix(f[4], prefix), "/")
		if !ok || last != "globalmount" || len(hash) != sha256.Size*2 || seen[hash] {
			continue
		}
		seen[hash] = true
		out = append(out, stagedMount{Hash: hash, Dev: f[2]})
	}
	return out, sc.Err()
}

// scanMounts lists the staged volumes of this node and marks those whose block device is gone.
func scanMounts(mountinfo, sysDir, pluginDir string) ([]stagedMount, error) {
	f, err := os.Open(mountinfo)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	blocks := filepath.Join(sysDir, "dev", "block")
	// without a readable sysfs every volume would look dead
	if e, err := os.ReadDir(blocks); err != nil || len(e) == 0 {
		return nil, fmt.Errorf("no block devices in %s: %w", blocks, err)
	}
	mounts, err := parseMounts(f, pluginDir)
	if err != nil {
		return nil, err
	}
	for i := range mounts {
		if strings.HasPrefix(mounts[i].Dev, "0:") {
			continue // no block device behind it (tmpfs, NFS, FUSE)
		}
		_, err := os.Stat(filepath.Join(blocks, mounts[i].Dev))
		mounts[i].Dead = os.IsNotExist(err)
	}
	return mounts, nil
}
