package webui

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/bzip2"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Archive limits mirror the Python backend constants of the same names.
const (
	maxArchiveFiles    = 10000
	maxArchiveExpanded = 1073741824
	maxArchiveMember   = 536870912
)

// procMountsPath is a variable so tests can point mount checks at a fixture.
var procMountsPath = "/proc/mounts"

// xzCommand resolves the xz decompressor for .txz/.tar.xz extraction;
// tests replace it with a fake. The Go standard library has no xz reader,
// so extraction streams through this fixed binary like Python's tarfile
// streams through lzma, with the same safe member handling afterwards.
var xzCommand = commandPath

var errArchiveExists = errors.New("archive would overwrite existing path")

// safeFilename mirrors Python safe_filename().
func safeFilename(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	if allowedName(name) && !strings.Contains(name, "..") {
		return name
	}
	return ""
}

// safeArchiveParts mirrors Python safe_archive_parts().
func safeArchiveParts(name string) ([]string, error) {
	if name == "" || len(name) > 4096 || strings.HasPrefix(name, "/") ||
		strings.Contains(name, "\\") || strings.ContainsRune(name, '\x00') ||
		(len(name) >= 2 && name[1] == ':' && isASCIILetter(name[0])) {
		return nil, fmt.Errorf("Archive contains an unsafe path")
	}
	for _, ch := range name {
		if ch < 32 || ch == 127 {
			return nil, fmt.Errorf("Archive contains an unsafe path")
		}
	}
	rawParts := strings.Split(name, "/")
	parts := make([]string, 0, len(rawParts))
	for _, part := range rawParts {
		if part == ".." {
			return nil, fmt.Errorf("Archive path traversal is not allowed")
		}
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	if len(parts) > 64 {
		return nil, fmt.Errorf("Archive path is too long")
	}
	for _, part := range parts {
		if len(part) > 255 {
			return nil, fmt.Errorf("Archive path is too long")
		}
	}
	return parts, nil
}

func isASCIILetter(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// containsMountpoint mirrors Python contains_mountpoint(): true when path
// is or contains a mounted filesystem; unreadable mount table means true.
func containsMountpoint(path string) bool {
	root := filepath.Clean(evalSymlinksOrSelf(path))
	data, err := os.ReadFile(procMountsPath)
	if err != nil {
		return true
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		mountpoint := filepath.Clean(evalSymlinksOrSelf(decodeMountField(fields[1])))
		if mountpoint == root || strings.HasPrefix(mountpoint, strings.TrimSuffix(root, "/")+"/") {
			return true
		}
	}
	return false
}

func evalSymlinksOrSelf(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

func decodeMountField(value string) string {
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+3 < len(value) {
			n := 0
			ok := true
			for j := 1; j <= 3; j++ {
				c := value[i+j]
				if c < '0' || c > '7' {
					ok = false
					break
				}
				n = n*8 + int(c-'0')
			}
			if ok {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(value[i])
	}
	return b.String()
}

type archiveResult struct {
	Files       int   `json:"files"`
	Directories int   `json:"directories"`
	Bytes       int64 `json:"bytes"`
}

// extractArchiveSafe mirrors Python extract_archive_safe(): zip or tar
// (plain/gzip/bzip2/xz) extraction with entry, member and expanded-size
// limits, no links or special files, no overwriting, no writes into the
// WebUI state directory, and rollback of everything created on failure.
func (a *App) extractArchiveSafe(archivePath, destination string) (archiveResult, error) {
	root := evalSymlinksOrSelf(destination)
	var createdFiles, createdDirs []string
	var totalSize int64
	count := 0

	ensureDirs := func(parts []string) (string, error) {
		current := root
		for _, part := range parts {
			current = filepath.Join(current, part)
			if a.isStatePath(current) {
				return "", fmt.Errorf("Archives may not write into WebUI state")
			}
			if fi, err := os.Lstat(current); err == nil {
				if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
					return "", fmt.Errorf("Archive conflicts with a non-directory path")
				}
			} else if os.IsNotExist(err) {
				if err := os.Mkdir(current, 0755); err != nil {
					return "", err
				}
				createdDirs = append(createdDirs, current)
			} else {
				return "", err
			}
		}
		return current, nil
	}

	writeMember := func(name string, source io.Reader, size int64, mode os.FileMode) error {
		parts, err := safeArchiveParts(name)
		if err != nil {
			return err
		}
		if len(parts) == 0 {
			return nil
		}
		if size < 0 || size > maxArchiveMember {
			return fmt.Errorf("Archive exceeds file-count or per-file limits")
		}
		totalSize += size
		if totalSize > maxArchiveExpanded {
			return fmt.Errorf("Expanded archive exceeds 1 GiB")
		}
		parent, err := ensureDirs(parts[:len(parts)-1])
		if err != nil {
			return err
		}
		target := filepath.Join(parent, parts[len(parts)-1])
		if a.isStatePath(target) {
			return fmt.Errorf("Archives may not write into WebUI state")
		}
		if _, err := os.Lstat(target); err == nil {
			return fmt.Errorf("%w: %s", errArchiveExists, parts[len(parts)-1])
		}
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode&0777)
		if err != nil {
			if os.IsExist(err) {
				return fmt.Errorf("%w: %s", errArchiveExists, parts[len(parts)-1])
			}
			return err
		}
		createdFiles = append(createdFiles, target)
		copied, copyErr := io.Copy(f, io.LimitReader(source, size+1))
		if copyErr == nil && copied > size {
			copyErr = fmt.Errorf("Archive member exceeds its declared size")
		}
		if copyErr == nil && copied != size {
			copyErr = fmt.Errorf("Archive member size does not match its header")
		}
		if copyErr == nil {
			copyErr = f.Sync()
		}
		if copyErr == nil {
			copyErr = f.Chmod(mode & 0777)
		}
		closeErr := f.Close()
		if copyErr == nil {
			copyErr = closeErr
		}
		return copyErr
	}

	countEntry := func() error {
		count++
		if count > maxArchiveFiles {
			return fmt.Errorf("Archive exceeds the 10,000-entry limit")
		}
		return nil
	}

	extract := func() error {
		if isZipFile(archivePath) {
			reader, err := zip.OpenReader(archivePath)
			if err != nil {
				return err
			}
			defer reader.Close()
			if len(reader.File) > maxArchiveFiles {
				return fmt.Errorf("Archive exceeds the 10,000-entry limit")
			}
			for _, info := range reader.File {
				if err := countEntry(); err != nil {
					return err
				}
				parts, err := safeArchiveParts(info.Name)
				if err != nil {
					return err
				}
				if len(parts) == 0 {
					continue
				}
				mode := info.Mode()
				if mode&os.ModeSymlink != 0 || !(mode.IsRegular() || mode.IsDir()) {
					// Python rejects link/special type bits; entries without
					// Unix type bits arrive as regular files in Go.
					return fmt.Errorf("Archive links and special files are not accepted")
				}
				if info.FileInfo().IsDir() {
					if _, err := ensureDirs(parts); err != nil {
						return err
					}
					continue
				}
				source, err := info.Open()
				if err != nil {
					return err
				}
				perm := mode.Perm()
				if perm == 0 {
					perm = 0644
				}
				err = writeMember(info.Name, source, int64(info.UncompressedSize64), perm)
				_ = source.Close()
				if err != nil {
					return err
				}
			}
			return nil
		}
		stream, closer, err := openTarStream(archivePath)
		if err != nil {
			return err
		}
		defer closer()
		reader := tar.NewReader(stream)
		for {
			header, err := reader.Next()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if err := countEntry(); err != nil {
				return err
			}
			parts, err := safeArchiveParts(header.Name)
			if err != nil {
				return err
			}
			if len(parts) == 0 {
				continue
			}
			switch header.Typeflag {
			case tar.TypeDir:
				if _, err := ensureDirs(parts); err != nil {
					return err
				}
			case tar.TypeReg, tar.TypeRegA:
				if err := writeMember(header.Name, reader, header.Size, os.FileMode(header.Mode)); err != nil {
					return err
				}
			default:
				return fmt.Errorf("Archive links and special files are not accepted")
			}
		}
	}

	if err := extract(); err != nil {
		for i := len(createdFiles) - 1; i >= 0; i-- {
			_ = os.Remove(createdFiles[i])
		}
		for i := len(createdDirs) - 1; i >= 0; i-- {
			_ = os.Remove(createdDirs[i])
		}
		return archiveResult{}, err
	}
	return archiveResult{Files: len(createdFiles), Directories: len(createdDirs), Bytes: totalSize}, nil
}

// isZipFile mirrors zipfile.is_zipfile() closely enough for routing:
// local-file, empty-archive or spanned-archive signatures.
func isZipFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	return magic[0] == 'P' && magic[1] == 'K' &&
		((magic[2] == 3 && magic[3] == 4) || (magic[2] == 5 && magic[3] == 6) || (magic[2] == 7 && magic[3] == 8))
}

// openTarStream detects plain/gzip/bzip2/xz tar by magic bytes, mirroring
// tarfile.open(mode='r|*').
func openTarStream(path string) (io.Reader, func(), error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	buffered := bufio.NewReader(f)
	magic, _ := buffered.Peek(6)
	closeFile := func() { _ = f.Close() }
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		gz, err := gzip.NewReader(buffered)
		if err != nil {
			closeFile()
			return nil, nil, err
		}
		return gz, func() { _ = gz.Close(); closeFile() }, nil
	case len(magic) >= 3 && string(magic[:3]) == "BZh":
		return bzip2.NewReader(buffered), closeFile, nil
	case len(magic) >= 6 && magic[0] == 0xfd && string(magic[1:6]) == "7zXZ\x00":
		xz := xzCommand("xz")
		if xz == "" {
			closeFile()
			return nil, nil, fmt.Errorf("xz decompressor is unavailable for .txz archives")
		}
		cmd := exec.Command(xz, "-dc", "--", path)
		cmd.Env = fixedEnv()
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			closeFile()
			return nil, nil, err
		}
		cmd.Stderr = io.Discard
		if err := cmd.Start(); err != nil {
			closeFile()
			return nil, nil, err
		}
		closeFile()
		return stdout, func() { _ = cmd.Wait() }, nil
	default:
		return buffered, closeFile, nil
	}
}

type tarEntry struct {
	path    string
	arcname string
	info    os.FileInfo
}

// createTarGz mirrors Python create_tar_gz(): archives a directory tree
// under arcname, skipping symlinks, state and sensitive paths and special
// files, with entry/content/compressed size limits.
func (a *App) createTarGz(sourcePath, archivePath, arcname string) (map[string]any, error) {
	root := evalSymlinksOrSelf(sourcePath)
	var entries []tarEntry
	count := 0
	var totalSize int64

	rootInfo, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	entries = append(entries, tarEntry{path: root, arcname: arcname, info: rootInfo})

	var walk func(dir, arc string) error
	walk = func(dir, arc string) error {
		items, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		names := make([]string, 0, len(items))
		for _, item := range items {
			names = append(names, item.Name())
		}
		sort.Strings(names)
		for _, name := range names {
			path := filepath.Join(dir, name)
			if a.isStatePath(path) || isSensitivePath(path) {
				continue
			}
			fi, err := os.Lstat(path)
			if err != nil {
				continue
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if fi.Mode().IsRegular() {
				totalSize += fi.Size()
			} else if !fi.IsDir() {
				continue
			}
			count++
			if count > maxArchiveFiles || totalSize > maxArchiveExpanded {
				return fmt.Errorf("Directory exceeds archive entry or 1 GiB content limit")
			}
			childArc := arc + "/" + name
			entries = append(entries, tarEntry{path: path, arcname: childArc, info: fi})
			if fi.IsDir() {
				if err := walk(path, childArc); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if rootInfo.IsDir() {
		if err := walk(root, arcname); err != nil {
			return nil, err
		}
	}
	return writeTarGz(entries, archivePath, count, totalSize)
}

// createTarGzSelection mirrors Python create_tar_gz_selection(): each item
// is stored under a numbered name so same-named entries cannot collide.
func (a *App) createTarGzSelection(items []tarSelectionItem, archivePath string) (map[string]any, error) {
	var entries []tarEntry
	count := 0
	var totalSize int64

	var addNode func(path, arcname string) error
	addNode = func(path, arcname string) error {
		if a.isStatePath(path) || isSensitivePath(path) {
			return nil
		}
		fi, err := os.Lstat(path)
		if err != nil {
			return nil
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if fi.Mode().IsRegular() {
			totalSize += fi.Size()
			count++
			if count > maxArchiveFiles || totalSize > maxArchiveExpanded {
				return fmt.Errorf("Selection exceeds archive entry or 1 GiB content limit")
			}
			entries = append(entries, tarEntry{path: path, arcname: arcname, info: fi})
			return nil
		}
		if !fi.IsDir() {
			return nil
		}
		if containsMountpoint(path) {
			return fmt.Errorf("Selection contains a mounted filesystem")
		}
		count++
		if count > maxArchiveFiles {
			return fmt.Errorf("Selection exceeds archive entry limit")
		}
		entries = append(entries, tarEntry{path: path, arcname: arcname, info: fi})
		names, err := readDirNames(path)
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := addNode(filepath.Join(path, name), strings.TrimSuffix(arcname, "/")+"/"+name); err != nil {
				return err
			}
		}
		return nil
	}
	for index, item := range items {
		if err := addNode(item.path, fmt.Sprintf("%03d-%s", index+1, item.name)); err != nil {
			return nil, err
		}
	}
	return writeTarGz(entries, archivePath, count, totalSize)
}

type tarSelectionItem struct {
	path string
	name string
}

func readDirNames(dir string) ([]string, error) {
	items, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, item.Name())
	}
	sort.Strings(names)
	return names, nil
}

func writeTarGz(entries []tarEntry, archivePath string, count int, totalSize int64) (map[string]any, error) {
	f, err := os.OpenFile(archivePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return nil, err
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	writeErr := func() error {
		for _, entry := range entries {
			header := &tar.Header{
				Name:    entry.arcname,
				Mode:    int64(entry.info.Mode().Perm()),
				ModTime: entry.info.ModTime(),
			}
			if entry.info.IsDir() {
				header.Typeflag = tar.TypeDir
				if !strings.HasSuffix(header.Name, "/") {
					header.Name += "/"
				}
				if err := tw.WriteHeader(header); err != nil {
					return err
				}
				continue
			}
			header.Typeflag = tar.TypeReg
			header.Size = entry.info.Size()
			if err := tw.WriteHeader(header); err != nil {
				return err
			}
			source, err := os.Open(entry.path)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(tw, source)
			_ = source.Close()
			if copyErr != nil {
				return copyErr
			}
		}
		return nil
	}()
	if writeErr == nil {
		writeErr = tw.Close()
	} else {
		_ = tw.Close()
	}
	if writeErr == nil {
		writeErr = gz.Close()
	} else {
		_ = gz.Close()
	}
	closeErr := f.Close()
	if writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		return nil, writeErr
	}
	fi, err := os.Stat(archivePath)
	if err != nil {
		return nil, err
	}
	if fi.Size() > maxArchiveExpanded {
		_ = os.Remove(archivePath)
		return nil, fmt.Errorf("Compressed archive exceeds 1 GiB")
	}
	return map[string]any{"entries": count, "bytes": totalSize, "archive_bytes": fi.Size()}, nil
}

// pythonTimestamp formats like datetime.utcfromtimestamp(...).isoformat()+'Z'.
func pythonTimestamp(t time.Time) string {
	u := t.UTC()
	base := u.Format("2006-01-02T15:04:05")
	if micros := u.Nanosecond() / 1000; micros != 0 {
		base += fmt.Sprintf(".%06d", micros)
	}
	return base + "Z"
}
