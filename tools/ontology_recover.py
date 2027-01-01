"""Compare one unfinished migration step with visible metadata, without replay."""
import argparse
import getpass
import json
from pathlib import Path
import sys

from tools.knowledge_base.client import ApiFailure, Client, ImportFailure
from tools.ontology_receipt import inspect_receipt
from tools.ontology_target import read_group, read_target


GUIDANCE = {
    "active_match": "可见生效定义与回执中的草稿一致。核对发布记录后重新预览剩余差异。",
    "draft_match": "可见草稿与回执一致。请在工作台核对草稿和发布记录，处理后重新预览。",
    "changed": "可见定义状态或内容与回执不同。请人工核对当前定义、草稿和发布记录。",
    "unknown": "缺少可验证的草稿标识、摘要或可见记录。请核对权限和目标状态，勿直接重放。",
}


def classify(pending, catalog, group):
    identity, etag = pending.get("id"), pending.get("etag")
    # The updating event carries the old current ETag, never the intended result.
    if not identity or not etag or pending["stage"] not in ("draft", "publishing", "active"):
        return "unknown"
    current = catalog["current"].get(identity)
    draft = catalog["drafts"].get(identity)
    if not current and not draft:
        return "unknown"
    row = draft or current
    item = row["definition"]
    if (item["name"] != pending["name"] or item["kind"] not in ("schema", "enum", "link")
            or item["kind"] != pending.get("kind", item["kind"])
            or (pending["action"] == "create" and item["groupId"] != group)
            or row["etag"] != etag or (current and current["status"] != "active")):
        return "changed"
    if not draft:
        for key, tag in pending.get("familyETags", {}).items():
            member = catalog["current"].get(key)
            if not member:
                return "unknown"
            if (member["status"] != "active" or member["etag"] != tag
                    or member["definition"]["kind"] != "schema" or key in catalog["drafts"]):
                return "changed"
    return "draft_match" if draft else "active_match"


def recover(args, client):
    receipt = inspect_receipt(args.path)
    target, pending = receipt.get("target"), receipt["pending"]
    if (not isinstance(target, dict) or target.get("url") != client.base_url
            or target.get("tenant") != args.tenant or target.get("category") != args.category
            or not all(isinstance(target.get(k), str) and target[k].strip() for k in ("groupId", "groupName"))):
        raise ImportFailure("回执缺少目标绑定或与指定环境不一致")
    if not pending:
        raise ImportFailure("回执没有未决步骤，请使用 ontology_receipt 核对进度")
    user = client.login(args.tenant, args.username, getpass.getpass("密码："))["user"]
    if user["tenantId"] != args.tenant:
        raise ImportFailure("实际登录租户与请求不一致")

    def snapshot():
        group = read_group(client, args.tenant, args.category, target["groupId"])
        if group["name"] != target["groupName"]:
            raise ImportFailure("目标分组已变更，请人工核对")
        return group, read_target(client, args.tenant, args.category)

    group, catalog = snapshot()
    if (group, catalog) != snapshot() or inspect_receipt(args.path) != receipt:
        raise ImportFailure("核对期间目标目录或回执发生变化，请重试")
    state = classify(pending, catalog, group["id"])
    return {"sha256": receipt["sha256"], "index": pending["index"], "state": state,
            "guidance": GUIDANCE[state]}


def main(argv=None):
    parser = argparse.ArgumentParser(description="只读核对迁移回执的未决步骤，不重放请求")
    parser.add_argument("path", type=Path)
    for option in ("url", "tenant", "username", "category"):
        parser.add_argument("--" + option, required=True)
    args = parser.parse_args(argv)
    try:
        client = Client(args.url)
        try:
            result = recover(args, client)
        finally:
            client.logout()
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return 0
    except ApiFailure as error:
        print(f"目标 API 请求失败（HTTP {error.status}）", file=sys.stderr)
    except ImportFailure as error:
        print(error, file=sys.stderr)
    except (OSError, ValueError, EOFError, KeyError, AttributeError, TypeError, RecursionError):
        print("无法核对回执、会话或目标目录", file=sys.stderr)
    return 1


if __name__ == "__main__":
    raise SystemExit(main())
