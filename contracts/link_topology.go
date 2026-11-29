package contracts

import "fmt"

func ValidateLinkTopology(link *Link) error {
	switch link.Topology {
	case "":
		return nil
	case "tree":
		if link.Cardinality != "1:N" && link.Cardinality != "1:1" {
			return fmt.Errorf("树关系要求子端最多一个父节点")
		}
	case "dag":
	default:
		return fmt.Errorf("关系拓扑只支持树或有向无环图")
	}
	if link.SourceSchemaID != link.TargetSchemaID || link.StorageBinding == nil || link.StorageBinding.Mode != "managed" {
		return fmt.Errorf("树与有向无环图需要同一对象模型两端和平台托管关系存储")
	}
	return nil
}
