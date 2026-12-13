package workspace

import (
	"context"
	"time"
)

// ArchiveEntry keeps parent metadata even when that parent's archive is older
// than the listing window. All timestamps are Unix milliseconds.
type ArchiveEntry struct {
	Kind          string `json:"kind"`
	ID            string `json:"id"`
	Name          string `json:"name"`
	At            int64  `json:"at"`
	ProjectID     string `json:"project_id,omitempty"`
	ProjectName   string `json:"project_name,omitempty"`
	ProjectAt     int64  `json:"project_at,omitempty"`
	WorkspaceID   string `json:"workspace_id,omitempty"`
	WorkspaceName string `json:"workspace_name,omitempty"`
	WorkspaceAt   int64  `json:"workspace_at,omitempty"`
	Inherited     bool   `json:"inherited,omitempty"`
	Detached      bool   `json:"detached,omitempty"`
}

// RecentArchives uses the session's own archive time in preference to an
// inherited one. Archiving a workspace must not re-date older archives.
func (s *Store) RecentArchives(ctx context.Context, before int64, afterKey string, limit int) ([]ArchiveEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
 WITH entries(kind,id,name,at,pid,wid,inherited,detached) AS (
  SELECT 'project',id,name,archived_at,NULL,NULL,0,0 FROM projects WHERE status='archived'
  UNION ALL
  SELECT 'workspace',id,title,archived_at,project_id,NULL,0,0 FROM workspaces WHERE status='archived'
  UNION ALL
  SELECT 'session',o.session_id,COALESCE(NULLIF(o.title,''),substr(s.last_prompt,1,160),''),
   COALESCE(o.self_archived_at,o.workspace_archived_at),o.project_id,o.workspace_id,
   o.self_archived_at IS NULL,o.deleted_workspace_id IS NOT NULL
  FROM session_organization o JOIN sessions s ON s.id=o.session_id
  WHERE o.self_archived_at IS NOT NULL OR o.workspace_archived_at IS NOT NULL
 )
 SELECT e.kind,e.id,e.name,e.at,COALESCE(p.id,''),COALESCE(p.name,''),COALESCE(p.archived_at,0),
  COALESCE(w.id,''),COALESCE(w.title,''),COALESCE(w.archived_at,0),e.inherited,e.detached
 FROM entries e LEFT JOIN projects p ON p.id=e.pid LEFT JOIN workspaces w ON w.id=e.wid
 WHERE e.at>=? AND (?=0 OR e.at<? OR (e.at=? AND e.kind||':'||e.id>?))
 ORDER BY e.at DESC,e.kind,e.id LIMIT ?`,
		time.Now().Add(-30*24*time.Hour).UnixMilli(), before, before, before, afterKey, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	entries := make([]ArchiveEntry, 0, limit)
	for rows.Next() {
		var e ArchiveEntry
		if err := rows.Scan(&e.Kind, &e.ID, &e.Name, &e.At, &e.ProjectID, &e.ProjectName, &e.ProjectAt, &e.WorkspaceID, &e.WorkspaceName, &e.WorkspaceAt, &e.Inherited, &e.Detached); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}
