package main

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ScanItem is one scanned candidate file.
type ScanItem struct {
	Source   string `json:"source"` // local abs path or webdav path
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Skipped  bool   `json:"skipped"`
	SkipWhy  string `json:"skip_why,omitempty"` // output_exists | too_large | not_image
	OutPath  string `json:"out_path"`           // resolved output target (mirror)
	RelDir   string `json:"rel_dir"`            // path relative to scan root, for mirroring
	Stem     string `json:"stem"`
	IsWebDAV bool   `json:"is_webdav"`
}

const maxInputRaw = 20 << 20 // worker input cap

// scanLocal walks root and collects whitelisted image files.
// outRoot: mirror output root (may be empty → outPath computed later at enqueue).
func scanLocal(root string, recursive bool, outRoot string, params Params) ([]ScanItem, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		// single file
		return singleItemLocal(root, outRoot, params)
	}
	var items []ScanItem
	walk := filepath.WalkDir
	if !recursive {
		walk = func(root string, fn fs.WalkDirFunc) error {
			entries, err := os.ReadDir(root)
			if err != nil {
				return fn(root, nil, err)
			}
			if err := fn(root, &dirEntry{d: true}, nil); err != nil {
				return err
			}
			for _, e := range entries {
				if err := fn(filepath.Join(root, e.Name()), e, nil); err != nil {
					return err
				}
			}
			return nil
		}
	}
	err = walk(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // skip unreadable entries
		}
		if d.IsDir() {
			base := filepath.Base(p)
			if p != root && (strings.HasPrefix(base, ".") || base == ".ffmpeg-processed") {
				return fs.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(p))
		if !extWhitelist[ext] {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		it := ScanItem{Source: p, Name: fi.Name(), Size: fi.Size(), IsWebDAV: false}
		rel, _ := filepath.Rel(root, p)
		it.RelDir = filepath.Dir(rel)
		it.Stem = strings.TrimSuffix(fi.Name(), filepath.Ext(fi.Name()))
		it.OutPath = mirrorLocalPath(outRoot, it.RelDir, it.Stem, params.extFor())
		if outRoot != "" {
			if _, err := os.Stat(it.OutPath); err == nil {
				it.Skipped, it.SkipWhy = true, "output_exists"
			}
		}
		if it.Size > maxInputRaw {
			it.Skipped, it.SkipWhy = true, "too_large"
		}
		items = append(items, it)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

func singleItemLocal(p string, outRoot string, params Params) ([]ScanItem, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	ext := strings.ToLower(filepath.Ext(p))
	if !extWhitelist[ext] {
		return nil, fmt.Errorf("not a whitelisted image: %s", ext)
	}
	it := ScanItem{Source: p, Name: fi.Name(), Size: fi.Size()}
	it.Stem = strings.TrimSuffix(fi.Name(), filepath.Ext(fi.Name()))
	it.OutPath = mirrorLocalPath(outRoot, ".", it.Stem, params.extFor())
	if outRoot != "" {
		if _, err := os.Stat(it.OutPath); err == nil {
			it.Skipped, it.SkipWhy = true, "output_exists"
		}
	}
	if it.Size > maxInputRaw {
		it.Skipped, it.SkipWhy = true, "too_large"
	}
	return []ScanItem{it}, nil
}

func mirrorLocalPath(outRoot, relDir, stem, ext string) string {
	if outRoot == "" {
		return ""
	}
	if relDir == "" || relDir == "." {
		return filepath.Join(outRoot, stem+ext)
	}
	return filepath.Join(outRoot, relDir, stem+ext)
}

// dirEntry/toFS adapt os.DirEntry for the non-recursive walker.
type dirEntry struct{ d bool }

func (e *dirEntry) Name() string               { return "" }
func (e *dirEntry) IsDir() bool                { return e.d }
func (e *dirEntry) Type() fs.FileMode          { return fs.ModeDir }
func (e *dirEntry) Info() (fs.FileInfo, error) { return nil, fs.ErrNotExist }

// scanWebDAV lists a dav directory (recursively by default) and resolves
// mirror output paths under webdavOutRoot.
func scanWebDAV(dav *WebDAV, dir string, recursive bool, webdavOutRoot string, params Params) ([]ScanItem, error) {
	dir = "/" + strings.Trim(dir, "/")
	var items []ScanItem
	var walkDir func(string, string) error
	walkDir = func(cur, relRoot string) error {
		entries, err := dav.ListDir(cur)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name
			if name == "" || name == "." || strings.HasPrefix(name, ".") {
				continue
			}
			child := strings.TrimSuffix(cur, "/") + "/" + name
			if e.IsDir {
				if recursive {
					if err := walkDir(child, relRoot); err != nil {
						return err
					}
				}
				continue
			}
			ext := strings.ToLower(filepath.Ext(name))
			if !extWhitelist[ext] {
				continue
			}
			rel := strings.TrimPrefix(strings.TrimSuffix(child, "/"), relRoot)
			rel = strings.TrimPrefix(rel, "/")
			relDir := path.Dir(rel)
			if relDir == "." {
				relDir = ""
			}
			stem := strings.TrimSuffix(name, filepath.Ext(name))
			it := ScanItem{
				Source: child, Name: name, Size: e.Size, IsWebDAV: true,
				RelDir: relDir, Stem: stem,
			}
			if webdavOutRoot != "" {
				if relDir == "" {
					it.OutPath = "/" + strings.Trim(webdavOutRoot, "/") + "/" + stem + params.extFor()
				} else {
					it.OutPath = "/" + strings.Trim(webdavOutRoot, "/") + "/" + relDir + "/" + stem + params.extFor()
				}
				if exists, err := dav.Exists(it.OutPath); err == nil && exists {
					it.Skipped, it.SkipWhy = true, "output_exists"
				}
			}
			if it.Size > maxInputRaw {
				it.Skipped, it.SkipWhy = true, "too_large"
			}
			items = append(items, it)
		}
		return nil
	}
	// relRoot = the scan root so mirror paths are relative to it
	if err := walkDir(dir, dir); err != nil {
		return nil, err
	}
	return items, nil
}
