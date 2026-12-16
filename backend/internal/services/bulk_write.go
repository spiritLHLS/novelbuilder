package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

const bulkWriteParameterLimit = 500

type bulkWriteExecutor interface {
	Exec(context.Context, string, ...interface{}) (database.CommandTag, error)
}

// executeBulkValues writes bounded multi-row statements. Callers keep
// transactions around related replacement operations, while this helper avoids
// one database round trip per row on both PostgreSQL and SQLite.
func executeBulkValues(
	ctx context.Context,
	executor bulkWriteExecutor,
	insertPrefix string,
	rows [][]interface{},
	fixedRowTail string,
	statementSuffix string,
) error {
	if len(rows) == 0 {
		return nil
	}
	columns := len(rows[0])
	if columns == 0 {
		return fmt.Errorf("bulk write rows must contain at least one parameter")
	}
	rowsPerChunk := max(1, bulkWriteParameterLimit/columns)
	for offset := 0; offset < len(rows); offset += rowsPerChunk {
		end := min(len(rows), offset+rowsPerChunk)
		var query strings.Builder
		query.WriteString(strings.TrimSpace(insertPrefix))
		query.WriteString(" VALUES ")
		args := make([]interface{}, 0, (end-offset)*columns)
		parameter := 1
		for rowIndex, row := range rows[offset:end] {
			if len(row) != columns {
				return fmt.Errorf("bulk write row %d has %d parameters, want %d", offset+rowIndex, len(row), columns)
			}
			if rowIndex > 0 {
				query.WriteByte(',')
			}
			query.WriteByte('(')
			for column := range row {
				if column > 0 {
					query.WriteByte(',')
				}
				fmt.Fprintf(&query, "$%d", parameter)
				parameter++
			}
			query.WriteString(fixedRowTail)
			query.WriteByte(')')
			args = append(args, row...)
		}
		if suffix := strings.TrimSpace(statementSuffix); suffix != "" {
			query.WriteByte(' ')
			query.WriteString(suffix)
		}
		if _, err := executor.Exec(ctx, query.String(), args...); err != nil {
			return fmt.Errorf("bulk write rows %d-%d: %w", offset+1, end, err)
		}
	}
	return nil
}
