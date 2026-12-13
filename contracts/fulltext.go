package contracts

import "fmt"

func ValidateFulltextIndexes(s *Schema) error {
	count := 0
	seen := map[string]bool{}
	for _, index := range s.Indexes {
		if index.Type == "" {
			continue
		}
		if index.Type != "fulltext" {
			return fmt.Errorf("索引类型不受支持")
		}
		count++
		if count > 8 || index.Unique || len(index.FieldIDs) != 1 || s.StorageBinding != nil || s.Mode != "schema_2_db" || s.StorageLayout != "single" {
			return fmt.Errorf("全文索引目前仅支持默认托管单表的单个文本属性，每模型至多八个")
		}
		found := false
		for _, field := range s.Properties {
			if field.ID != index.FieldIDs[0] {
				continue
			}
			found = field.Calculation == nil && field.FileKind == "" && !field.Deprecated && (field.DataType == "string" || field.DataType == "text" || field.DataType == "longtext")
		}
		if !found || seen[index.FieldIDs[0]] {
			return fmt.Errorf("全文索引需要不重复的普通文本属性")
		}
		seen[index.FieldIDs[0]] = true
	}
	return nil
}
