// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC license.

package treap

import "testing"

func TestDeletePreservesHeapOrder(t *testing.T) {
	// Fix the priorities so rotations on both sides and ties are covered
	// independently of the random priorities assigned by Put.
	for _, priorities := range [][2]int{{1, 2}, {2, 1}, {1, 1}} {
		root := newTreapNode([]byte{2}, nil, 0)
		root.left = newTreapNode([]byte{1}, nil, priorities[0])
		root.right = newTreapNode([]byte{3}, nil, priorities[1])
		size := nodeSize(root) + nodeSize(root.left) + nodeSize(root.right)
		before := newImmutable(root, 3, size)
		after := before.Delete(root.key)
		if !before.Has(root.key) || root.left == nil || root.right == nil {
			t.Fatal("immutable deletion changed the previous snapshot")
		}
		mutable := &Mutable{root: root, count: 3, totalSize: size}
		mutable.Delete(root.key)
		for name, current := range map[string]*treapNode{
			"immutable": after.root, "mutable": mutable.root,
		} {
			if current.priority != min(priorities[0], priorities[1]) {
				t.Errorf("%s: wrong child promoted for %v", name, priorities)
			}
			if current.left == nil && current.right == nil {
				t.Errorf("%s: lost sibling for %v", name, priorities)
			}
		}
	}
}
