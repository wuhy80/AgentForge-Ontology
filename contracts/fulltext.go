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
		if count > 8 || index.Unique || len(index.FieldIDs) != 1 || s.StorageLayout != "single" || s.StorageBinding == nil && s.Mode != "schema_2_db" || s.StorageBinding != nil && s.Mode != "db_2_schema" && s.Mode != "schema_2_db" {
			return fmt.Errorf("全文索引支持默认托管单表或外部MySQL单主表的单个文本属性，每模型至多八个")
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
	if count > 0 && s.StorageBinding != nil {
		b := s.StorageBinding
		for _, p := range s.Properties {
			m := p.Mapping
			if m == nil || m.DataSourceID != b.DataSourceID || m.Table != "" && m.Table != b.Table || m.Namespace != "" && b.Namespace != "" && m.Namespace != b.Namespace {
				return fmt.Errorf("外部全文检索仅支持所有属性映射到同一主表")
			}
		}
	}
	return nil
}
