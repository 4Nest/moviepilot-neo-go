package db

import (
	"path/filepath"
	"strings"
)

// strmPathInRootsWhere 生成基于 strm_path 的根目录前缀过滤条件（SQLite/PostgreSQL 均支持 LIKE ... ESCAPE '\'）。
// roots 为空时返回空条件，表示不限制范围。
func strmPathInRootsWhere(roots []string) (string, []any) {
	clauses := make([]string, 0, len(roots))
	args := make([]any, 0, len(roots)*2)
	seen := make(map[string]struct{}, len(roots))
	for _, raw := range roots {
		root := strings.TrimSpace(raw)
		if root == "" {
			continue
		}
		root = filepath.ToSlash(filepath.Clean(root))
		if root == "." || root == "/" || root == "" {
			continue
		}
		if _, dup := seen[root]; dup {
			continue
		}
		seen[root] = struct{}{}
		clauses = append(clauses, `(strm_path = ? OR strm_path LIKE ? ESCAPE '\')`)
		args = append(args, root, escapeStrmLikePrefix(root)+"/%")
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return "(" + strings.Join(clauses, " OR ") + ")", args
}

func escapeStrmLikePrefix(raw string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(raw)
}
