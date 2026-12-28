package publish

import (
	"context"

	"go.kenn.io/agentsview/internal/db"
)

// sessionStore reads the sessions that go into an export.
type sessionStore interface {
	GetSession(ctx context.Context, id string) (*db.Session, error)
	GetAllMessages(ctx context.Context, sessionID string) ([]db.Message, error)
	GetChildSessions(ctx context.Context, parentID string) ([]db.Session, error)
}

// LoadSessionTree loads a session and, up to depth, its child sessions.
func LoadSessionTree(
	ctx context.Context,
	store sessionStore,
	sessionID string,
	depth string,
	reveal bool,
	visited map[string]bool,
	level int,
) (*SessionTree, error) {
	if visited[sessionID] {
		return nil, nil
	}
	visited[sessionID] = true

	sess, err := store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, nil
	}
	msgs, err := store.GetAllMessages(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	tree := &SessionTree{
		Session:          sess,
		Messages:         Messages(msgs, reveal),
		AnchoredChildren: map[string]*SessionTree{},
	}
	if !shouldLoadMarkdownChildren(depth, level) {
		return tree, nil
	}
	children, err := store.GetChildSessions(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	anchored := markdownAnchoredChildIDs(msgs)
	for _, child := range children {
		childTree, err := LoadSessionTree(ctx, store, child.ID, depth, reveal, visited, level+1)
		if err != nil {
			return nil, err
		}
		if childTree == nil || childTree.Session == nil {
			continue
		}
		if anchored[child.ID] {
			tree.AnchoredChildren[child.ID] = childTree
			continue
		}
		tree.AppendedChildren = append(tree.AppendedChildren, childTree)
	}
	return tree, nil
}
