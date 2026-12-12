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
