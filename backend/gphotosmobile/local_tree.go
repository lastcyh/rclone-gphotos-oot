package gphotosmobile

import (
	"database/sql"
	"fmt"
	"path"
	"strings"
)

func (c *Cache) createLocalTreeTables() error {
	_, err := c.db.Exec(`
	CREATE TABLE IF NOT EXISTS local_tree_files (
		dedup_key TEXT PRIMARY KEY,
		virtual_path TEXT NOT NULL UNIQUE
	)`)
	if err != nil {
		return fmt.Errorf("failed to create local_tree_files table: %w", err)
	}

	_, err = c.db.Exec(`
	CREATE TABLE IF NOT EXISTS local_tree_dirs (
		dir_path TEXT PRIMARY KEY
	)`)
	if err != nil {
		return fmt.Errorf("failed to create local_tree_dirs table: %w", err)
	}

	_, err = c.db.Exec(`CREATE INDEX IF NOT EXISTS idx_local_tree_vpath ON local_tree_files(virtual_path)`)
	if err != nil {
		return fmt.Errorf("failed to create local_tree index: %w", err)
	}

	return nil
}

func cleanVirtualPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.Trim(path.Clean("/"+p), "/")
	if p == "." {
		return ""
	}
	return p
}

// GetLocalPath returns the mapped virtual path for a dedup/media key, or empty if unmapped.
func (c *Cache) GetLocalPath(dKey string) (string, error) {
	var vp string
	err := c.db.QueryRow(`SELECT virtual_path FROM local_tree_files WHERE dedup_key = ?`, dKey).Scan(&vp)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return vp, err
}

// GetDedupByLocalPath returns the dedup/media key mapped to virtualPath, or empty if not found.
func (c *Cache) GetDedupByLocalPath(virtualPath string) (string, error) {
	vp := cleanVirtualPath(virtualPath)
	if vp == "" {
		return "", nil
	}
	var dKey string
	err := c.db.QueryRow(`SELECT dedup_key FROM local_tree_files WHERE virtual_path = ?`, vp).Scan(&dKey)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return dKey, err
}

// SetLocalPath binds a dedup/media key to a virtual path and ensures parent directories exist.
func (c *Cache) SetLocalPath(dKey, virtualPath string) error {
	vp := cleanVirtualPath(virtualPath)
	if dKey == "" || vp == "" {
		return fmt.Errorf("invalid dedup key or virtual path")
	}
	if dir := path.Dir(vp); dir != "." && dir != "/" && dir != "" {
		_ = c.AddLocalDir(dir)
	}
	// If another entry occupies the exact target path, replace it cleanly
	_, err := c.db.Exec(`DELETE FROM local_tree_files WHERE virtual_path = ? AND dedup_key != ?`, vp, dKey)
	if err != nil {
		return err
	}
	_, err = c.db.Exec(`
		INSERT INTO local_tree_files (dedup_key, virtual_path)
		VALUES (?, ?)
		ON CONFLICT(dedup_key) DO UPDATE SET virtual_path = excluded.virtual_path`,
		dKey, vp,
	)
	return err
}

// DeleteLocalPath removes a dedup/media key mapping.
func (c *Cache) DeleteLocalPath(dKey string) error {
	if dKey == "" {
		return nil
	}
	_, err := c.db.Exec(`DELETE FROM local_tree_files WHERE dedup_key = ?`, dKey)
	return err
}

// AddLocalDir registers dirPath and all its ancestor directories in local_tree_dirs.
func (c *Cache) AddLocalDir(dirPath string) error {
	dp := cleanVirtualPath(dirPath)
	if dp == "" {
		return nil
	}
	parts := strings.Split(dp, "/")
	cur := ""
	for _, part := range parts {
		if part == "" {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		if _, err := c.db.Exec(`INSERT OR IGNORE INTO local_tree_dirs (dir_path) VALUES (?)`, cur); err != nil {
			return err
		}
	}
	return nil
}

// ListLocalDirs returns all explicitly created directory paths.
func (c *Cache) ListLocalDirs() ([]string, error) {
	rows, err := c.db.Query(`SELECT dir_path FROM local_tree_dirs`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var dirs []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		dirs = append(dirs, d)
	}
	return dirs, rows.Err()
}

// RemoveLocalDir removes dirPath from local_tree_dirs if it has no child dirs or files.
func (c *Cache) RemoveLocalDir(dirPath string) (bool, error) {
	dp := cleanVirtualPath(dirPath)
	if dp == "" {
		return false, nil
	}
	prefix := dp + "/%"

	var cnt int
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM local_tree_files WHERE virtual_path LIKE ?`, prefix).Scan(&cnt); err != nil {
		return false, err
	}
	if cnt > 0 {
		return false, nil
	}
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM local_tree_dirs WHERE dir_path LIKE ?`, prefix).Scan(&cnt); err != nil {
		return false, err
	}
	if cnt > 0 {
		return false, nil
	}
	_, err := c.db.Exec(`DELETE FROM local_tree_dirs WHERE dir_path = ?`, dp)
	return true, err
}

// MoveLocalDir renames/moves a directory and all mapped files/subdirs under it.
func (c *Cache) MoveLocalDir(srcDir, dstDir string) error {
	src := cleanVirtualPath(srcDir)
	dst := cleanVirtualPath(dstDir)
	if src == "" || dst == "" {
		return fmt.Errorf("cannot move root directory")
	}
	if src == dst {
		return nil
	}

	tx, err := c.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Move files under src/
	srcPrefix := src + "/"
	rows, err := tx.Query(`SELECT dedup_key, virtual_path FROM local_tree_files WHERE virtual_path LIKE ?`, srcPrefix+"%")
	if err != nil {
		return err
	}
	type pair struct{ k, p string }
	var fileUpdates []pair
	for rows.Next() {
		var k, p string
		if err := rows.Scan(&k, &p); err != nil {
			_ = rows.Close()
			return err
		}
		fileUpdates = append(fileUpdates, pair{k, dst + "/" + strings.TrimPrefix(p, srcPrefix)})
	}
	_ = rows.Close()

	for _, u := range fileUpdates {
		if _, err := tx.Exec(`UPDATE local_tree_files SET virtual_path = ? WHERE dedup_key = ?`, u.p, u.k); err != nil {
			return err
		}
	}

	// Move dirs matching src or src/*
	drows, err := tx.Query(`SELECT dir_path FROM local_tree_dirs WHERE dir_path = ? OR dir_path LIKE ?`, src, srcPrefix+"%")
	if err != nil {
		return err
	}
	var oldDirs []string
	for drows.Next() {
		var d string
		if err := drows.Scan(&d); err != nil {
			_ = drows.Close()
			return err
		}
		oldDirs = append(oldDirs, d)
	}
	_ = drows.Close()

	for _, d := range oldDirs {
		if _, err := tx.Exec(`DELETE FROM local_tree_dirs WHERE dir_path = ?`, d); err != nil {
			return err
		}
	}
	for _, d := range oldDirs {
		newD := dst
		if strings.HasPrefix(d, srcPrefix) {
			newD = dst + "/" + strings.TrimPrefix(d, srcPrefix)
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO local_tree_dirs (dir_path) VALUES (?)`, newD); err != nil {
			return err
		}
	}
	// Ensure dst itself and its ancestors exist
	parts := strings.Split(dst, "/")
	cur := ""
	for _, part := range parts {
		if part == "" {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO local_tree_dirs (dir_path) VALUES (?)`, cur); err != nil {
			return err
		}
	}

	return tx.Commit()
}
