package content

import (
	"context"
	"fmt"
)

// Rows returns every content_objects row, column name to value, as stored. Test only.
func Rows(ctx context.Context, e *Extension) ([]map[string]string, error) {
	rows, err := e.deps.DB.Raw().QueryContext(ctx, `SELECT * FROM content_objects ORDER BY asset_id, variant`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := map[string]string{}
		for i, c := range cols {
			if b, ok := vals[i].([]byte); ok {
				row[c] = string(b)
			} else {
				row[c] = fmt.Sprint(vals[i])
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
