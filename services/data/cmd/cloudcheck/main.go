// Command cloudcheck probes an operator-provided external source without
// saving it, reading business rows or migrating a database.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/data"
)

func main() {
	if !run(os.Getenv, os.Stdout) {
		os.Exit(1)
	}
}

func run(get func(string) string, out io.Writer) bool {
	policy, err := data.NewSourceNetworkPolicy(get("ONTOLOGY_SOURCE_NETWORK_RULES"), get("ONTOLOGY_SOURCE_CA_FILES"))
	if err != nil {
		fmt.Fprintln(out, "请核对 ONTOLOGY_SOURCE_NETWORK_RULES 与 ONTOLOGY_SOURCE_CA_FILES")
		return false
	}
	password := get("ONTOLOGY_CLOUD_PASSWORD")
	input := c.DataSourceInput{
		Name: "云库预检", Driver: get("ONTOLOGY_CLOUD_DRIVER"), Host: get("ONTOLOGY_CLOUD_HOST"),
		Database: get("ONTOLOGY_CLOUD_DATABASE"), Username: get("ONTOLOGY_CLOUD_USERNAME"),
		Password: &password, TLSMode: "verify-full", ChannelBinding: get("ONTOLOGY_CLOUD_CHANNEL_BINDING"),
	}
	if port := get("ONTOLOGY_CLOUD_PORT"); port != "" {
		input.Port, err = strconv.Atoi(port)
		if err != nil || input.Port < 1 || input.Port > 65535 {
			fmt.Fprintln(out, "请核对 ONTOLOGY_CLOUD_PORT")
			return false
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return report(out, data.CheckCloudSource(ctx, input, policy))
}

func report(out io.Writer, result data.CloudCheck) bool {
	fmt.Fprintf(out, "预检结果 %s\nTLS 严格验证连接成功 %t\n版本系列 %s %s\n外部来源版本兼容 %t\n", result.Code, result.Connected, result.Driver, result.VersionLine, result.Compatible)
	if result.Code != "ok" {
		return false
	}
	if result.Driver == "mysql" {
		fmt.Fprintln(out, "仅检查当前账号直接获得的库级权限，不含全局、角色和单表授权。")
	} else {
		fmt.Fprintln(out, "CREATE 检查 public 模式，其他项分别检查是否至少有一张普通表或分区表具备相应表级权限及模式使用权。")
	}
	fmt.Fprintf(out, "CREATE %t  SELECT %t  INSERT %t  UPDATE %t  DELETE %t\n", result.Create, result.Select, result.Insert, result.Update, result.Delete)
	fmt.Fprintln(out, "权限仅供参考，未测试业务读写、行策略或建表。")
	return true
}
