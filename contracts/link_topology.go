package contracts

import "fmt"

func ValidateLinkTopology(link *Link) error {
	if link.CascadeDeleteParts && !link.Composition {
		return fmt.Errorf("仅托管组合归属关系可以开启显式级联删除部件")
	}
	if link.RequiredOwner && !link.Composition {
		return fmt.Errorf("仅组合归属关系可以要求部件必须有整体")
	}
	if link.Composition && (link.StorageBinding == nil || link.StorageBinding.Mode != "managed" ||
		link.Cardinality != "1:N" && link.Cardinality != "1:1" || link.OnDelete != "restrict" ||
		link.Temporal || link.Ordered || link.ContextSchemaID != "" || link.Topology != "") {
		return fmt.Errorf("组合归属仅支持 1:N 或 1:1 的托管关系，采用限制删除，不能同时设置拓扑、顺序、上下文或有效时间")
	}
	if link.Temporal && (link.Ordered || link.Topology != "" || link.ContextSchemaID != "" || link.StorageBinding == nil || link.StorageBinding.Mode != "managed") {
		return fmt.Errorf("有效时间仅支持无顺序、无拓扑、无上下文的托管关系")
	}
	if link.Ordered && (link.Topology != "" || link.ContextSchemaID != "" || link.StorageBinding == nil || link.StorageBinding.Mode != "managed") {
		return fmt.Errorf("有序成员需要普通托管关系，以每个来源对象作为顺序范围")
	}
	if link.ContextSchemaID != "" && (link.Topology == "" || !definitionUUID.MatchString(link.ContextSchemaID)) {
		return fmt.Errorf("上下文必须绑定树或 DAG 的稳定模型标识")
	}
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
