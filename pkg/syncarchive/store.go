// Package syncarchive stores immutable event bodies outside the hot database.
package syncarchive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const prefix = `{"_syncArchiveV1":"`

var digestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// Digest hashes exact bytes, independently of the wire protocol's canonical hash.
func Digest(raw []byte) string { h := sha256.Sum256(raw); return hex.EncodeToString(h[:]) }

func IsReference(raw []byte) bool { return bytes.HasPrefix(raw, []byte(prefix)) }

// Resolve refuses missing, corrupt, oversized or substituted archives.
func Resolve(root string, raw []byte) ([]byte, error) {
	if !IsReference(raw) {
		return raw, nil
	}
	if !filepath.IsAbs(root) {
		return nil, errors.New("absolute sync archive directory required")
	}
	if len(raw) < len(prefix)+64+2 || string(raw[len(raw)-2:]) != `"}` {
		return nil, errors.New("invalid sync archive reference")
	}
	locator := string(raw[len(prefix) : len(raw)-2])
	if pack, digest, ok := strings.Cut(locator, ":"); ok {
		if root == "" || !digestPattern.MatchString(pack) || !digestPattern.MatchString(digest) {
			return nil, errors.New("invalid sync archive bundle reference")
		}
		file, err := os.Open(filepath.Join(root, pack+".tar.gz"))
		if err != nil {
			return nil, err
		}
		compressed, err := io.ReadAll(io.LimitReader(file, (4<<20)+1))
		_ = file.Close()
		if err != nil {
			return nil, err
		}
		if len(compressed) > 4<<20 || Digest(compressed) != pack {
			return nil, errors.New("sync archive bundle integrity failure")
		}
		z, err := gzip.NewReader(bytes.NewReader(compressed))
		if err != nil {
			return nil, err
		}
		defer z.Close()
		tr := tar.NewReader(io.LimitReader(z, 4<<20))
		for range 100 {
			header, err := tr.Next()
			if err != nil {
				return nil, errors.New("sync archive bundle entry missing")
			}
			if header.Size < 0 || header.Size > 2<<20 {
				return nil, errors.New("sync archive entry too large")
			}
			if header.Name != digest {
				continue
			}
			body, err := io.ReadAll(tr)
			if err != nil || Digest(body) != digest {
				return nil, errors.New("sync archive entry integrity failure")
			}
			return body, nil
		}
		return nil, errors.New("sync archive bundle entry missing")
	}
	digest := locator
	if root == "" || !digestPattern.MatchString(digest) {
		return nil, errors.New("sync archive directory required")
	}
	f, err := os.Open(filepath.Join(root, digest+".json.gz"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer z.Close()
	body, err := io.ReadAll(io.LimitReader(z, (2<<20)+1))
	if err != nil || len(body) > 2<<20 || Digest(body) != digest {
		return nil, errors.New("sync archive integrity failure")
	}
	return body, nil
}

// StoreBatch packs a bounded page into one immutable archive, avoiding one
// filesystem inode per event. Each reference checks both pack and entry hashes.
func StoreBatch(root string, bodies [][]byte) ([][]byte, error) {
	return StoreCheckedBatch(root, bodies, "")
}

// StoreCheckedBatch can pin the exact pack measured by the operator before
// creating any files. Legacy callers use StoreBatch without this condition.
func StoreCheckedBatch(root string, bodies [][]byte, expectedPack string) ([][]byte, error) {
	if !filepath.IsAbs(root) || len(bodies) < 1 || len(bodies) > 100 {
		return nil, errors.New("invalid sync archive batch")
	}
	var buffer bytes.Buffer
	z := gzip.NewWriter(&buffer)
	tr := tar.NewWriter(z)
	size := 0
	seen := map[string]bool{}
	for _, body := range bodies {
		size += len(body)
		if len(body) == 0 || size > 2<<20 || IsReference(body) {
			return nil, errors.New("invalid sync archive batch size")
		}
		digest := Digest(body)
		if seen[digest] {
			continue
		}
		seen[digest] = true
		if err := tr.WriteHeader(&tar.Header{Name: digest, Mode: 0600, Size: int64(len(body))}); err != nil {
			return nil, err
		}
		if _, err := tr.Write(body); err != nil {
			return nil, err
		}
	}
	if err := tr.Close(); err != nil {
		return nil, err
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	pack := Digest(buffer.Bytes())
	if expectedPack != "" && (pack != expectedPack || size <= buffer.Len()+len(bodies)*(len(prefix)+129+2)) {
		return nil, errors.New("sync archive changed or does not save space")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("sync archive directory must be private and not a symlink")
	}
	f, err := os.CreateTemp(root, ".sync-pack-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(buffer.Bytes())
	if e := f.Sync(); err == nil {
		err = e
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return nil, err
	}
	target := filepath.Join(root, pack+".tar.gz")
	if _, e := os.Stat(target); os.IsNotExist(e) {
		err = os.Rename(f.Name(), target)
	} else if e != nil {
		err = e
	}
	if err != nil {
		return nil, err
	}
	directory, err := os.Open(root)
	if err != nil {
		return nil, err
	}
	err = directory.Sync()
	_ = directory.Close()
	if err != nil {
		return nil, err
	}
	refs := make([][]byte, 0, len(bodies))
	for _, body := range bodies {
		ref := []byte(prefix + pack + ":" + Digest(body) + `"}`)
		if _, err := Resolve(root, ref); err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, nil
}
