package gitlab

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
)

// IncludeExists resolves CI includes through the commit endpoint, which accepts branch, tag and commit refs.
func (c *Client) IncludeExists(ctx context.Context, project, ref string) (bool, error) {
	if ref == "" {
		p, err := c.Project(ctx, project)
		if IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		ref = p.DefaultBranch
		if ref == "" {
			return false, nil
		}
	}
	_, err := c.do(ctx, http.MethodGet, "projects/"+PathID(project)+"/repository/commits/"+url.PathEscape(ref), nil, nil)
	if IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// BranchHasOpenMergeRequest reports whether updating branch could trigger an MR pipeline.
func (c *Client) BranchHasOpenMergeRequest(ctx context.Context, pid int, branch string) (bool, error) {
	var rows []json.RawMessage
	_, err := c.do(ctx, http.MethodGet, projectPath(pid, "merge_requests?state=opened&per_page=1&source_branch="+url.QueryEscape(branch)), nil, &rows)
	return len(rows) > 0, err
}
