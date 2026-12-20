package webadmin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const (
	StorageCategoryActive            = "active_attachments"
	StorageCategoryArchivedOrDeleted = "archived_or_deleted"
	StorageCategoryOrphanFiles       = "orphan_files"
)

type scannedFile struct {
	name     string
	fullPath string
	size     int64
	category string
}

func scanAttachmentRoot(ctx context.Context, root string, refs map[string]string) (string, []scannedFile, error) {
	_ = ctx
	trimmed := strings.TrimSpace(root)
	if trimmed == "" {
		return "", nil, nil
	}
	absRoot, err := filepath.Abs(trimmed)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Stat(absRoot)
	if errors.Is(err, os.ErrNotExist) {
		return absRoot, []scannedFile{}, nil
	}
	if err != nil {
		return "", nil, err
	}
	if !info.IsDir() {
		return "", nil, errors.New("attachment_root is not a directory")
	}
	evalRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", nil, err
	}

	entries, err := os.ReadDir(evalRoot)
	if err != nil {
		return "", nil, err
	}
	files := make([]scannedFile, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		// Skip subdirectories (including logos/), dotfiles/temp files, and symlinks.
		if entry.IsDir() || name == "logos" || strings.HasPrefix(name, ".") {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		if filepath.Base(name) != name || strings.Contains(name, string(filepath.Separator)) {
			continue
		}
		fullPath := filepath.Clean(filepath.Join(evalRoot, name))
		if filepath.Dir(fullPath) != evalRoot || !strings.HasPrefix(fullPath, evalRoot+string(filepath.Separator)) {
			continue
		}
		lstat, err := os.Lstat(fullPath)
		if err != nil || !lstat.Mode().IsRegular() {
			continue
		}
		category := StorageCategoryOrphanFiles
		if refCat, ok := refs[name]; ok {
			switch refCat {
			case StorageCategoryActive:
				category = StorageCategoryActive
			case StorageCategoryArchivedOrDeleted:
				category = StorageCategoryArchivedOrDeleted
			}
		}
		files = append(files, scannedFile{
			name:     name,
			fullPath: fullPath,
			size:     lstat.Size(),
			category: category,
		})
	}
	return evalRoot, files, nil
}

func buildStorageResponse(root string, files []scannedFile) StorageResponse {
	categories := []StorageCategory{
		{ID: StorageCategoryActive, Label: "Active Attachments", Reclaimable: false},
		{ID: StorageCategoryArchivedOrDeleted, Label: "Archived or Deleted", Reclaimable: true},
		{ID: StorageCategoryOrphanFiles, Label: "Orphan Files", Reclaimable: true},
	}
	idxByID := map[string]int{
		StorageCategoryActive:            0,
		StorageCategoryArchivedOrDeleted: 1,
		StorageCategoryOrphanFiles:       2,
	}
	var total int64
	for _, f := range files {
		idx, ok := idxByID[f.category]
		if !ok {
			continue
		}
		categories[idx].Bytes += f.size
		categories[idx].FileCount++
		total += f.size
	}
	return StorageResponse{
		TotalBytes:     total,
		AttachmentRoot: root,
		Categories:     categories,
	}
}

func cleanupAttachmentFiles(ctx context.Context, root string, refs map[string]string, requested map[string]bool) (reclaimedBytes int64, deletedFiles int, cleanedRefIDs []string, err error) {
	evalRoot, files, err := scanAttachmentRoot(ctx, root, refs)
	if err != nil {
		return 0, 0, nil, err
	}
	if evalRoot == "" {
		return 0, 0, nil, nil
	}
	prefix := evalRoot + string(filepath.Separator)
	for _, f := range files {
		if f.category == StorageCategoryActive || !requested[f.category] {
			continue
		}
		// Double-check containment and non-symlink before deletion.
		cleaned := filepath.Clean(f.fullPath)
		if filepath.Dir(cleaned) != evalRoot || !strings.HasPrefix(cleaned, prefix) {
			continue
		}
		lstat, statErr := os.Lstat(cleaned)
		if statErr != nil || !lstat.Mode().IsRegular() {
			continue
		}
		if rmErr := os.Remove(cleaned); rmErr != nil {
			if errors.Is(rmErr, os.ErrNotExist) {
				continue
			}
			return reclaimedBytes, deletedFiles, cleanedRefIDs, rmErr
		}
		reclaimedBytes += lstat.Size()
		deletedFiles++
		if f.category == StorageCategoryArchivedOrDeleted {
			cleanedRefIDs = append(cleanedRefIDs, f.name)
		}
	}
	return reclaimedBytes, deletedFiles, cleanedRefIDs, nil
}
