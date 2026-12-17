package netbox

import (
	"context"
	"crypto/sha256"
	"fmt"
)

func (c *Client) readObjectMedia(ctx context.Context, m *Model, o Object) {
	for _, f := range m.Fields {
		if !f.IsFile() {
			continue
		}
		key := "_koc_media_" + f.Name
		delete(o, key)
		delete(o, key+"_error")
		u, _ := o[f.Name].(string)
		if u == "" {
			continue
		}
		data, err := c.Download(ctx, u)
		if err != nil {
			o[key+"_error"] = "cannot read " + f.Name
			continue
		}
		o[key] = fmt.Sprintf("sha256:%x", sha256.Sum256(data))
	}
}

func uncheckedMedia(fields []Field, src, dst Object) string {
	for _, f := range fields {
		if !f.IsFile() || isEmpty(src[f.Name]) {
			continue
		}
		for _, o := range []Object{src, dst} {
			if !isEmpty(o[f.Name]) && isEmpty(o["_koc_media_"+f.Name]) {
				return f.Name + ": media content unchecked"
			}
		}
	}
	return ""
}
