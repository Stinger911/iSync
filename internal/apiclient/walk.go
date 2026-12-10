package apiclient

import (
	"context"
	"path"
)

// WalkByList lists every descendant of root using one List call per
// folder. It is the fallback for clients that do not implement Walker.
// See Walker for skip.
func WalkByList(ctx context.Context, c Client, session Session, root string, skip func(rel string) bool) ([]Item, error) {
	root = path.Clean("/" + root)
	var out []Item
	queue := []string{root}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		items, err := c.List(ctx, session, dir)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			if it.IsDir && skip != nil && skip(RelTo(root, path.Clean(it.Path))) {
				continue
			}
			out = append(out, it)
			if it.IsDir {
				queue = append(queue, it.Path)
			}
		}
	}
	return out, nil
}
