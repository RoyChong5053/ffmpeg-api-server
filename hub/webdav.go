package main

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// WebDAV client: minimal set needed by the hub (propfind/get/put/move/delete).
type WebDAV struct {
	BaseURL string
	User    string
	Pass    string
	client  *http.Client
}

func NewWebDAV(cfg WebDAVConfig) *WebDAV {
	return &WebDAV{
		BaseURL: strings.TrimRight(cfg.URL, "/"),
		User:    cfg.User,
		Pass:    cfg.Pass,
		client:  &http.Client{Timeout: 120 * time.Second},
	}
}

type propfindResponse struct {
	XMLName xml.Name `xml:"multistatus"`
	Resps   []struct {
		Href     string `xml:"href"`
		Propstat struct {
			Prop struct {
				ResourceType []struct {
					Collection struct{} `xml:"collection"`
				} `xml:"resourcetype"`
				GetContentLength int64  `xml:"getcontentlength"`
				GetContentType   string `xml:"getcontenttype"`
			} `xml:"prop"`
			Status string `xml:"status"`
		} `xml:"propstat"`
	} `xml:"response"`
}

type davEntry struct {
	Href   string // url-decoded path relative to the dav root, e.g. "/photos/a.jpg"
	Name   string
	Size   int64
	IsDir  bool
	Status string
}

func (d *WebDAV) do(req *http.Request, maxRetries int) (*http.Response, error) {
	req.SetBasicAuth(d.User, d.Pass)
	var lastErr error
	for i := 0; i < maxRetries; i++ {
		resp, err := d.client.Do(req)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		// body must be recreated per attempt for PUT/GET with readers; callers
		// pass body-free or replayable requests here (we only retry connect errors)
		time.Sleep(time.Duration(i+1) * time.Second)
	}
	return nil, lastErr
}

// ListDir returns entries of a dav directory (Depth: 1).
func (d *WebDAV) ListDir(dir string) ([]davEntry, error) {
	u := d.BaseURL + encodePath(dir)
	req, err := http.NewRequest("PROPFIND", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Depth", "1")
	resp, err := d.do(req, 2)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("PROPFIND %s: HTTP %d", dir, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	var pr propfindResponse
	if err := xml.Unmarshal(body, &pr); err != nil {
		return nil, fmt.Errorf("parse PROPFIND %s: %w", dir, err)
	}
	base := strings.TrimRight(d.BaseURL, "/")
	out := make([]davEntry, 0, len(pr.Resps))
	for _, r := range pr.Resps {
		href := r.Href
		// strip the base URL prefix if present, then url-decode
		p := href
		if strings.HasPrefix(p, base) {
			p = p[len(base):]
		}
		decoded, err := url.PathUnescape(p)
		if err != nil {
			decoded = p
		}
		if !strings.HasPrefix(decoded, "/") {
			decoded = "/" + decoded
		}
		out = append(out, davEntry{
			Href:   decoded,
			Name:   path.Base(strings.TrimSuffix(decoded, "/")),
			Size:   r.Propstat.Prop.GetContentLength,
			IsDir:  len(r.Propstat.Prop.ResourceType) > 0, // resourcetype collection
			Status: r.Propstat.Status,
		})
	}
	return out, nil
}

// Get downloads a remote file.
func (d *WebDAV) Get(remotePath string) ([]byte, error) {
	req, err := http.NewRequest("GET", d.BaseURL+encodePath(remotePath), nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.do(req, 2)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("GET %s: HTTP %d", remotePath, resp.StatusCode)
	}
	// worker input cap is 20MB raw; refuse early with a clear error
	data, err := io.ReadAll(io.LimitReader(resp.Body, (20<<20)+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > 20<<20 {
		return nil, fmt.Errorf("source too large (>20MB)")
	}
	return data, nil
}

// Put uploads data to a remote path.
func (d *WebDAV) Put(remotePath string, data []byte) error {
	req, err := http.NewRequest("PUT", d.BaseURL+encodePath(remotePath), bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(data))
	resp, err := d.do(req, 2)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("PUT %s: HTTP %d %s", remotePath, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// Move renames/moves a remote resource.
func (d *WebDAV) Move(src, dst string) error {
	req, err := http.NewRequest("MOVE", d.BaseURL+encodePath(src), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Destination", d.BaseURL+encodePath(dst))
	req.Header.Set("Overwrite", "T")
	resp, err := d.do(req, 2)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("MOVE %s -> %s: HTTP %d", src, dst, resp.StatusCode)
	}
	return nil
}

// Delete removes a remote resource.
func (d *WebDAV) Delete(remotePath string) error {
	req, err := http.NewRequest("DELETE", d.BaseURL+encodePath(remotePath), nil)
	if err != nil {
		return err
	}
	resp, err := d.do(req, 2)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 && resp.StatusCode != 404 {
		return fmt.Errorf("DELETE %s: HTTP %d", remotePath, resp.StatusCode)
	}
	return nil
}

// Exists checks a remote path (PROPFIND Depth: 0).
func (d *WebDAV) Exists(remotePath string) (bool, error) {
	req, err := http.NewRequest("PROPFIND", d.BaseURL+encodePath(remotePath), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Depth", "0")
	resp, err := d.do(req, 1)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	switch {
	case resp.StatusCode/100 == 2:
		return true, nil
	case resp.StatusCode == 404:
		return false, nil
	default:
		return false, fmt.Errorf("PROPFIND %s: HTTP %d", remotePath, resp.StatusCode)
	}
}

// Test checks connectivity (PROPFIND Depth: 0 on root).
func (d *WebDAV) Test() error {
	req, err := http.NewRequest("PROPFIND", d.BaseURL+"/", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Depth", "0")
	resp, err := d.do(req, 1)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 && resp.StatusCode != 401 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == 401 {
		return fmt.Errorf("authentication failed (401)")
	}
	return nil
}

// encodePath percent-encodes each path segment, preserving slashes.
func encodePath(p string) string {
	p = strings.TrimPrefix(p, "/")
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return "/" + strings.Join(segs, "/")
}
