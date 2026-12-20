package contracts

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

func ValidateLinkProperties(l *Link) error {
	if len(l.Properties) == 0 {
		return nil
	}
	if len(l.Properties) > 16 || l.StorageBinding == nil || l.StorageBinding.Mode != "managed" {
		return fmt.Errorf("仅托管关系支持最多 16 个关系属性")
	}
	ids, names := map[string]bool{}, map[string]bool{}
	for _, p := range l.Properties {
		name := strings.ToLower(p.Name)
		if !definitionUUID.MatchString(p.ID) || ids[p.ID] || names[name] || name == "" || strings.TrimSpace(p.Name) != p.Name || utf8.RuneCountInString(p.Name) > 128 || strings.IndexFunc(p.Name, unicode.IsControl) >= 0 {
			return fmt.Errorf("关系属性需要有效且唯一的标识和名称")
		}
		ids[p.ID], names[name] = true, true
		switch p.DataType {
		case "string", "int64", "boolean", "decimal":
		default:
			return fmt.Errorf("关系属性仅支持短文本、整数、布尔和小数")
		}
	}
	return nil
}

// Link grants predating property support used both [] and ["*"] for the
// entire operation. Explicit property UUIDs or LinkPropertyScope narrow grants.
func ValidateLinkGrant(operation, resource string, scoped bool, read, write []string) error {
	if scoped && (resource == "*" || operation != "link.query" && operation != "link.create") {
		return fmt.Errorf("属性范围仅支持具体关系的查询或建立")
	}
	for i, fields := range [][]string{read, write} {
		if len(fields) == 0 || len(fields) == 1 && fields[0] == "*" {
			continue
		}
		if resource == "*" || len(fields) > 16 || i == 0 && operation != "link.query" || i == 1 && operation != "link.create" {
			return fmt.Errorf("仅具体关系的查询可限定可读属性，建立可限定可写属性")
		}
		for _, id := range fields {
			if !definitionUUID.MatchString(id) {
				return fmt.Errorf("关系授权需要有效属性标识")
			}
		}
	}
	return nil
}

type LinkWriteCapabilities struct {
	ContextSchemaID string   `json:"contextSchemaId,omitempty"`
	Temporal        bool     `json:"temporal"`
	LinkID          string   `json:"linkId"`
	CanQuery        bool     `json:"canQuery"`
	CanCreate       bool     `json:"canCreate"`
	CanDelete       bool     `json:"canDelete"`
	Ordered         bool     `json:"ordered"`
	ReadableFields  []string `json:"readableFields"`
	WritableFields  []string `json:"writableFields"`
	EditableFields  []string `json:"editableFields"`
}
