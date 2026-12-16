package database

import (
	"database/sql/driver"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

type TextArray []string

func (TextArray) GormDataType() string {
	return "text_array"
}

func (TextArray) GormDBDataType(db *gorm.DB, _ *schema.Field) string {
	if db.Dialector.Name() == "postgres" {
		return "text[]"
	}
	return "text"
}

func (a TextArray) Value() (driver.Value, error) {
	if len(a) == 0 {
		return "{}", nil
	}
	escaped := make([]string, 0, len(a))
	for _, v := range a {
		v = strings.ReplaceAll(v, `\`, `\\`)
		v = strings.ReplaceAll(v, `"`, `\"`)
		escaped = append(escaped, `"`+v+`"`)
	}
	return "{" + strings.Join(escaped, ",") + "}", nil
}

func (a *TextArray) Scan(value interface{}) error {
	if value == nil {
		*a = nil
		return nil
	}
	raw, ok := value.(string)
	if !ok {
		if b, ok := value.([]byte); ok {
			raw = string(b)
		} else {
			return fmt.Errorf("scan text array: unsupported %T", value)
		}
	}
	parsed, err := parseTextArray(raw)
	if err != nil {
		return fmt.Errorf("scan text array: %w", err)
	}
	*a = parsed
	return nil
}

func parseTextArray(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '{' || raw[len(raw)-1] != '}' {
		return nil, fmt.Errorf("invalid array literal")
	}
	body := raw[1 : len(raw)-1]
	if body == "" {
		return []string{}, nil
	}

	result := make([]string, 0, strings.Count(body, ",")+1)
	for offset := 0; offset < len(body); {
		var element strings.Builder
		quoted := body[offset] == '"'
		if quoted {
			offset++
			closed := false
			for offset < len(body) {
				current := body[offset]
				offset++
				switch current {
				case '\\':
					if offset >= len(body) {
						return nil, fmt.Errorf("unterminated escape at byte %d", offset-1)
					}
					element.WriteByte(body[offset])
					offset++
				case '"':
					closed = true
				default:
					element.WriteByte(current)
				}
				if closed {
					break
				}
			}
			if !closed {
				return nil, fmt.Errorf("unterminated quoted element")
			}
		} else {
			for offset < len(body) && body[offset] != ',' {
				current := body[offset]
				offset++
				if current == '\\' {
					if offset >= len(body) {
						return nil, fmt.Errorf("unterminated escape at byte %d", offset-1)
					}
					current = body[offset]
					offset++
				}
				element.WriteByte(current)
			}
			if element.String() == "NULL" {
				return nil, fmt.Errorf("NULL elements are not supported")
			}
		}

		result = append(result, element.String())
		if offset == len(body) {
			break
		}
		if body[offset] != ',' {
			return nil, fmt.Errorf("unexpected byte %q at byte %d", body[offset], offset)
		}
		offset++
		if offset == len(body) {
			return nil, fmt.Errorf("trailing array delimiter")
		}
	}
	return result, nil
}

type JSONB []byte

func (JSONB) GormDataType() string {
	return "json"
}

func (JSONB) GormDBDataType(db *gorm.DB, _ *schema.Field) string {
	if db.Dialector.Name() == "postgres" {
		return "jsonb"
	}
	return "text"
}

func (j JSONB) Value() (driver.Value, error) {
	if len(j) == 0 {
		return nil, nil
	}
	return string(j), nil
}

func (j *JSONB) Scan(value interface{}) error {
	if value == nil {
		*j = nil
		return nil
	}
	switch v := value.(type) {
	case []byte:
		*j = append((*j)[0:0], v...)
	case string:
		*j = append((*j)[0:0], v...)
	default:
		return fmt.Errorf("scan json: unsupported %T", value)
	}
	return nil
}

type PlotElementSchema struct {
	ID          string `gorm:"type:uuid;primaryKey"`
	MaterialID  string `gorm:"type:uuid;not null"`
	ElementType string `gorm:"type:varchar(30);not null"`
	Content     string `gorm:"type:text;not null"`
	Vector      string `gorm:"type:vector(1024)"`
	CreatedAt   *time.Time
}

func (PlotElementSchema) TableName() string { return "quarantine_zone.plot_elements" }

type PlotElementSQLiteSchema struct {
	ID          string `gorm:"type:uuid;primaryKey"`
	MaterialID  string `gorm:"type:uuid;not null"`
	ElementType string `gorm:"type:varchar(30);not null"`
	Content     string `gorm:"type:text;not null"`
	Vector      string `gorm:"type:vector(1024)"`
	CreatedAt   *time.Time
}

func (PlotElementSQLiteSchema) TableName() string { return "plot_elements" }
