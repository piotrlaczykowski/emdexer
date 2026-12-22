package vfs

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

func getMaxArchiveEntrySize() int64 {
	const defaultSize = int64(10 * 1024 * 1024) // 10MB
	raw := os.Getenv("EMDEX_MAX_ARCHIVE_ENTRY_SIZE")
	if raw == "" {
		return defaultSize
	}
	num, unit := raw, int64(1)
	if v, ok := strings.CutSuffix(raw, "MB"); ok {
		num, unit = v, 1024*1024
	} else if v, ok := strings.CutSuffix(raw, "GB"); ok {
		num, unit = v, 1024*1024*1024
	}
	n, err := strconv.ParseInt(strings.TrimSpace(num), 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt64/unit {
		log.Printf("[vfs] EMDEX_MAX_ARCHIVE_ENTRY_SIZE=%q is invalid; using default 10MB", raw)
		return defaultSize
	}
	return n * unit
}

func sanitizeArchivePath(p string) (string, error) {
	v := filepath.Clean(p)
	if filepath.IsAbs(v) || strings.HasPrefix(v, ".."+string(filepath.Separator)) || v == ".." {
		return "", fmt.Errorf("invalid archive path: %s", p)
	}
	return v, nil
}

type ArchiveFileSystem struct {
	baseFS FileSystem
}

func NewArchiveFileSystem(base FileSystem) *ArchiveFileSystem {
	return &ArchiveFileSystem{baseFS: base}
}

type ArchiveEntry struct {
	Name    string
	Content []byte
	IsDir   bool
	Size    int64
	MTime   time.Time
}

var (
	maxArchiveBytes     int64
	maxArchiveBytesOnce sync.Once
)

// getMaxArchiveBytes returns the maximum archive size in bytes, parsed once from
// EMDEX_MAX_ARCHIVE_MB (default 512 MB). The result is cached via sync.Once.
func getMaxArchiveBytes() int64 {
	maxArchiveBytesOnce.Do(func() {
		maxSizeStr := os.Getenv("EMDEX_MAX_ARCHIVE_MB")
		maxMB := int64(512) // 512 MB default
		if maxSizeStr != "" {
			if _, err := fmt.Sscanf(maxSizeStr, "%d", &maxMB); err != nil || maxMB <= 0 {
				maxMB = 512 // fall back to default on invalid input
			}
		}
		maxArchiveBytes = maxMB * 1024 * 1024
	})
	return maxArchiveBytes
}

func (a *ArchiveFileSystem) IndexArchive(path string) ([]ArchiveEntry, error) {
	ext := strings.ToLower(filepath.Ext(path))
	file, err := a.baseFS.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	// Check archive size limit
	maxSize := getMaxArchiveBytes()
	buf, err := io.ReadAll(io.LimitReader(file, maxSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) > maxSize {
		return nil, fmt.Errorf("archive exceeds maximum size limit of %d MB", maxSize/(1024*1024))
	}

	switch {
	case ext == ".zip":
		return a.readZip(buf, path)
	case ext == ".tar":
		return a.readTar(buf, path)
	case ext == ".gz" || strings.HasSuffix(path, ".tar.gz"):
		return a.readTarGz(buf, path)
	case ext == ".7z":
		return a.read7z(buf)
	case ext == ".iso":
		return a.readIso(buf)
	}

	return nil, fmt.Errorf("unsupported archive type: %s", ext)
}

func (a *ArchiveFileSystem) readZip(buf []byte, archivePath string) ([]ArchiveEntry, error) {
	reader, err := zip.NewReader(bytes.NewReader(buf), int64(len(buf)))
	if err != nil {
		return nil, err
	}

	var entries []ArchiveEntry
	for _, f := range reader.File {
		cleanPath, err := sanitizeArchivePath(f.Name)
		if err != nil {
			log.Printf("[vfs] Skipping archive entry (path traversal): archive=%s entry=%s err=%v", archivePath, f.Name, err)
			continue
		}
		rc, err := f.Open()
		if err != nil {
			log.Printf("[vfs] Skipping archive entry (open failed): archive=%s entry=%s err=%v", archivePath, f.Name, err)
			continue
		}
		// Limit archive entry size
		maxSize := getMaxArchiveEntrySize()
		content, _ := io.ReadAll(io.LimitReader(rc, maxSize))
		_ = rc.Close()

		entries = append(entries, ArchiveEntry{
			Name:    cleanPath,
			Content: content,
			IsDir:   f.FileInfo().IsDir(),
			Size:    f.FileInfo().Size(),
			MTime:   f.Modified,
		})
	}
	return entries, nil
}

func (a *ArchiveFileSystem) readTar(buf []byte, archivePath string) ([]ArchiveEntry, error) {
	tr := tar.NewReader(bytes.NewReader(buf))
	var entries []ArchiveEntry
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}

		var content []byte
		cleanPath, err := sanitizeArchivePath(header.Name)
		if err != nil {
			log.Printf("[vfs] Skipping archive entry (path traversal): archive=%s entry=%s err=%v", archivePath, header.Name, err)
			continue
		}
		if header.Typeflag == tar.TypeReg {
			// Limit tar entry size
			maxSize := getMaxArchiveEntrySize()
			content, _ = io.ReadAll(io.LimitReader(tr, maxSize))
		}

		entries = append(entries, ArchiveEntry{
			Name:    cleanPath,
			Content: content,
			IsDir:   header.Typeflag == tar.TypeDir,
			Size:    header.Size,
			MTime:   header.ModTime,
		})
	}
	return entries, nil
}

func (a *ArchiveFileSystem) readTarGz(buf []byte, archivePath string) ([]ArchiveEntry, error) {
	gr, err := gzip.NewReader(bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	defer gr.Close()

	// Limit decompression size to prevent ZIP bomb
	maxSize := getMaxArchiveBytes()
	uncompressed, err := io.ReadAll(io.LimitReader(gr, maxSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(uncompressed)) > maxSize {
		return nil, fmt.Errorf("decompressed archive exceeds maximum size limit of %d MB", maxSize/(1024*1024))
	}

	return a.readTar(uncompressed, archivePath)
}

func (a *ArchiveFileSystem) read7z(buf []byte) ([]ArchiveEntry, error) {
	// 7z implementation placeholder - using '7zz' or '7z' CLI if available
	// Better: Use a library like "github.com/saracen/go7z"
	return nil, fmt.Errorf("7z support requires external lib or CLI")
}

func (a *ArchiveFileSystem) readIso(buf []byte) ([]ArchiveEntry, error) {
	// ISO implementation placeholder
	return nil, fmt.Errorf("iso support requires external lib or CLI")
}
