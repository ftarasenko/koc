package gitlab

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// LFSObject is one Git LFS object a pointer file names.
type LFSObject struct {
	OID  string `json:"oid"`
	Size int64  `json:"size"`
}

// lfsPointerMax is the size limit of a pointer file in the Git LFS spec.
const lfsPointerMax = 1024

// LFSPointers lists the LFS objects that pointer files reachable from revs name.
func (g Git) LFSPointers(ctx context.Context, dir string, revs []string) ([]LFSObject, error) {
	if len(revs) == 0 {
		return nil, nil
	}
	out, err := g.run(ctx, dir, nil, append([]string{"rev-list", "--objects"}, revs...)...)
	if err != nil {
		return nil, err
	}
	var ids bytes.Buffer
	for _, line := range strings.Split(string(out), "\n") {
		if id, _, _ := strings.Cut(line, " "); id != "" {
			ids.WriteString(id + "\n")
		}
	}
	out, err = g.runInput(ctx, dir, ids.Bytes(), "cat-file", "--batch-check=%(objectname) %(objecttype) %(objectsize)")
	if err != nil {
		return nil, err
	}
	var small bytes.Buffer
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[1] == "blob" {
			if n, _ := strconv.Atoi(f[2]); n < lfsPointerMax {
				small.WriteString(f[0] + "\n")
			}
		}
	}
	if small.Len() == 0 {
		return nil, nil
	}
	out, err = g.runInput(ctx, dir, small.Bytes(), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	return parsePointers(out)
}

// parsePointers reads `git cat-file --batch` output and keeps the blobs that
// are LFS pointers, each object once.
func parsePointers(out []byte) ([]LFSObject, error) {
	r := bufio.NewReader(bytes.NewReader(out))
	seen := map[string]bool{}
	var objs []LFSObject
	for {
		header, err := r.ReadString('\n')
		if errors.Is(err, io.EOF) {
			return objs, nil
		}
		if err != nil {
			return nil, err
		}
		f := strings.Fields(header)
		if len(f) != 3 {
			return nil, fmt.Errorf("git cat-file: unexpected header %q", header)
		}
		n, err := strconv.Atoi(f[2])
		if err != nil {
			return nil, fmt.Errorf("git cat-file: unexpected header %q", header)
		}
		body := make([]byte, n+1) // the content and its trailing newline
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, err
		}
		if o, ok := parsePointer(body[:n]); ok && !seen[o.OID] {
			seen[o.OID] = true
			objs = append(objs, o)
		}
	}
}

func parsePointer(b []byte) (LFSObject, bool) {
	if !bytes.HasPrefix(b, []byte("version https://git-lfs.github.com/spec/v1\n")) {
		return LFSObject{}, false
	}
	var o LFSObject
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "oid sha256:"); ok {
			o.OID = v
		}
		if v, ok := strings.CutPrefix(line, "size "); ok {
			o.Size, _ = strconv.ParseInt(v, 10, 64)
		}
	}
	return o, len(o.OID) == 64 && o.Size >= 0
}

type lfsAction struct {
	Href   string            `json:"href"`
	Header map[string]string `json:"header"`
}

type lfsBatchObject struct {
	LFSObject
	Actions map[string]lfsAction `json:"actions"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// lfsBatch asks the LFS server of repository repoURL for transfer actions.
func (c *Client) lfsBatch(ctx context.Context, repoURL, op string, objs []LFSObject) ([]lfsBatchObject, error) {
	if err := validateRepoURL(c.cfg.URL, repoURL); err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{"operation": op, "transfers": []string{"basic"}, "objects": objs})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(repoURL, "/")+"/info/lfs/objects/batch", bytes.NewReader(body))
	if err != nil {
		return nil, safeError("creating LFS batch request", err)
	}
	req.Header.Set("Accept", "application/vnd.git-lfs+json")
	req.Header.Set("Content-Type", "application/vnd.git-lfs+json")
	req.Header.Set("Authorization", c.basicAuth())
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, safeError("LFS batch "+op+": failed", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, safeError("reading LFS batch response: failed", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("LFS batch %s: HTTP %d", op, resp.StatusCode)
	}
	var out struct {
		Objects []lfsBatchObject `json:"objects"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, safeError("LFS batch "+op+": failed", err)
	}
	want := make(map[string]int64, len(objs))
	for _, o := range objs {
		want[o.OID] = o.Size
	}
	for _, o := range out.Objects {
		if size, ok := want[o.OID]; !ok || size != o.Size {
			return nil, errors.New("LFS batch: unexpected, duplicate or mismatched object")
		}
		delete(want, o.OID)
		if o.Error == nil {
			action, present := o.Actions[op]
			if (op == "download" || present) && action.Href == "" {
				return nil, fmt.Errorf("LFS batch: missing %s action", op)
			}
		}
	}
	if len(want) != 0 {
		return nil, errors.New("LFS batch: incomplete object response")
	}
	return out.Objects, nil
}

// basicAuth is how GitLab's git and LFS endpoints take an API token.
func (c *Client) basicAuth() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+c.cfg.Token))
}

// MissingLFS returns the objects among objs that the LFS store of dst lacks.
func MissingLFS(ctx context.Context, dst *Client, dstRepo string, objs []LFSObject) ([]LFSObject, error) {
	if len(objs) == 0 {
		return nil, nil
	}
	res, err := dst.lfsBatch(ctx, dstRepo, "download", objs)
	if err != nil {
		return nil, err
	}
	byOID := make(map[string]lfsBatchObject, len(res))
	for _, o := range res {
		byOID[o.OID] = o
	}
	var out []LFSObject
	for _, want := range objs {
		o := byOID[want.OID]
		if o.Error != nil {
			if o.Error.Code != http.StatusNotFound {
				return nil, fmt.Errorf("LFS object: server error %d", o.Error.Code)
			}
			out = append(out, want)
			continue
		}
	}
	return out, nil
}

// CopyLFS copies objs from the LFS store of srcRepo to that of dstRepo,
// staging each in tmpDir and checking its sha256 on the way.
func CopyLFS(ctx context.Context, src, dst *Client, srcRepo, dstRepo string, objs []LFSObject, tmpDir string) error {
	if len(objs) == 0 {
		return nil
	}
	down, err := src.lfsBatch(ctx, srcRepo, "download", objs)
	if err != nil {
		return fmt.Errorf("source: %w", err)
	}
	up, err := dst.lfsBatch(ctx, dstRepo, "upload", objs)
	if err != nil {
		return fmt.Errorf("destination: %w", err)
	}
	upByOID := map[string]lfsBatchObject{}
	for _, o := range up {
		upByOID[o.OID] = o
	}
	for _, d := range down {
		if d.Error != nil {
			return fmt.Errorf("source LFS object: server error %d", d.Error.Code)
		}
		u := upByOID[d.OID]
		if u.Error != nil {
			return fmt.Errorf("destination LFS object: server error %d", u.Error.Code)
		}
	}
	for _, d := range down {
		u := upByOID[d.OID]
		if _, ok := u.Actions["upload"]; !ok {
			continue
		}
		if err := copyLFSObject(ctx, src, dst, d, u, tmpDir); err != nil {
			return fmt.Errorf("LFS object %s: %w", d.OID, err)
		}
	}
	return nil
}

func copyLFSObject(ctx context.Context, src, dst *Client, d, u lfsBatchObject, tmpDir string) error {
	f, err := os.CreateTemp(tmpDir, "lfs-*")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	resp, err := src.lfsTransfer(ctx, http.MethodGet, d.Actions["download"], nil, 0)
	if err != nil {
		return safeError("LFS download: failed", err)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return safeError("LFS download: failed", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != d.OID || n != d.Size {
		return fmt.Errorf("download: got %d bytes with sha256 %s", n, got)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	resp, err = dst.lfsTransfer(ctx, http.MethodPut, u.Actions["upload"], f, d.Size)
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	_ = resp.Body.Close()
	if v, ok := u.Actions["verify"]; ok {
		body, _ := json.Marshal(d.LFSObject)
		resp, err = dst.lfsTransfer(ctx, http.MethodPost, v, bytes.NewReader(body), int64(len(body)))
		if err != nil {
			return fmt.Errorf("verify: %w", err)
		}
		_ = resp.Body.Close()
	}
	return nil
}

// lfsTransfer performs one action the batch answer gave. Its own headers carry
// the credentials; the token is added only for this instance's host.
func (c *Client) lfsTransfer(ctx context.Context, method string, a lfsAction, body io.Reader, size int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.Href, body)
	if err != nil {
		return nil, safeError("creating LFS transfer request", err)
	}
	if body != nil {
		req.ContentLength = size
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/vnd.git-lfs+json")
	}
	for k, v := range a.Header {
		req.Header.Set(k, v)
	}
	if req.Header.Get("Authorization") == "" && sameHost(a.Href, c.cfg.URL) {
		req.Header.Set("Authorization", c.basicAuth())
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, safeError("LFS transfer: request failed", err)
	}
	if resp.StatusCode/100 != 2 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("LFS transfer: HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

func sameHost(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && ua.Scheme == ub.Scheme && ua.Host == ub.Host
}
