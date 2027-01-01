"""Inspect a pending step and optionally resume the exact family publication."""
import argparse
import getpass
import json
from pathlib import Path
import sys

from tools.knowledge_base.client import ApiFailure, Client, ImportFailure
from tools.ontology_properties import canonical_uuid
from tools.ontology_receipt import inspect_receipt
from tools.ontology_target import read_group, read_target


GUIDANCE = {
    "active_match": "可见生效定义与回执中的草稿一致。核对发布记录后重新预览剩余差异。",
    "draft_match": "可见草稿与回执一致。请在工作台核对草稿和发布记录，处理后重新预览。",
    "changed": "可见定义状态或内容与回执不同。请人工核对当前定义、草稿和发布记录。",
    "unknown": "缺少可验证的草稿标识、摘要或可见记录。请核对权限和目标状态，勿直接重放。",
    "activation_pending": "当前定义已提交，整族激活尚未确认。核对原计划后可显式恢复。",
    "prepare_pending": "整族准备或提交尚未确认。核对原计划后可显式恢复。",
    "rejected": "整族发布已被拒绝，请核对草稿并重新预览。",
}


def classify(pending, catalog, group):
    identity, etag = pending.get("id"), pending.get("etag")
    # The updating event carries the old current ETag, never the intended result.
    if not identity or not etag or pending["stage"] not in ("draft", "publishing", "family_publication", "active"):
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


def family_state(publication, pending, tenant, catalog, state):
    tags = pending["familyETags"]
    status = publication.get("status")
    members = publication.get("members")
    if (publication.get("tenantId") != tenant or not canonical_uuid(publication.get("id"))
            or ("publicationId" in pending and publication["id"] != pending["publicationId"])
            or publication.get("rootId") != pending["id"] or publication.get("planETag") != pending["planETag"]
            or publication.get("changeKind") or publication.get("ancestors")
            or status not in ("preparing", "prepare_failed", "committed", "activation_pending", "succeeded", "rejected")
            or not isinstance(members, list) or len(members) != len(tags)
            or {m["definitionId"]: m["etag"] for m in members} != tags
            or any(m.get("status") != status for m in members)):
        raise ImportFailure("继承族发布记录与回执不一致")
    if state in ("changed", "unknown"):
        return state
    before = status in ("preparing", "prepare_failed", "rejected")
    if state != ("draft_match" if before else "active_match"):
        return "changed"
    for member in members:
        key = member["definitionId"]
        row = catalog["current"].get(key)
        if not row:
            return "unknown"
        if (row["status"] != "active" or row["definition"]["kind"] != "schema"
                or row["definition"]["name"] != member["name"]
                or (before and row["etag"] != member["previousETag"])
                or (key != pending["id"] and key in catalog["drafts"])):
            return "changed"
    if status == "rejected":
        return "rejected"
    if before:
        return "prepare_pending"
    return "active_match" if status == "succeeded" else "activation_pending"


def recover(args, client):
    receipt = inspect_receipt(args.path)
    target, pending = receipt.get("target"), receipt["pending"]
    if (not isinstance(target, dict) or target.get("url") != client.base_url
            or target.get("tenant") != args.tenant or target.get("category") != args.category
            or not all(isinstance(target.get(k), str) and target[k].strip() for k in ("groupId", "groupName"))):
        raise ImportFailure("回执缺少目标绑定或与指定环境不一致")
    if not pending:
        raise ImportFailure("回执没有未决步骤，请使用 ontology_receipt 核对进度")
    operation = pending.get("publicationId")
    resume = args.resume_family
    if resume is not None and (not pending.get("familyETags") or resume != pending.get("planETag")):
        raise ImportFailure("恢复须使用回执中的继承族原计划摘要")
    path = None
    if operation:
        path = "/api/metadata/schema-family-publications/" + operation
    elif pending.get("familyETags"):
        if not canonical_uuid(pending["id"]):
            raise ImportFailure("回执中的继承族根模型标识无效")
        path = f"/api/metadata/definitions/{pending['id']}/family-publication?planETag={pending['planETag']}"
    user = client.login(args.tenant, args.username, getpass.getpass("密码："))["user"]
    if user["tenantId"] != args.tenant:
        raise ImportFailure("实际登录租户与请求不一致")

    def snapshot():
        group = read_group(client, args.tenant, args.category, target["groupId"])
        if group["name"] != target["groupName"]:
            raise ImportFailure("目标分组已变更，请人工核对")
        catalog = read_target(client, args.tenant, args.category)
        publication = None
        if path:
            try:
                publication = client.request("GET", path)
            except ApiFailure as error:
                if not operation and error.status in (404, 409):
                    raise ImportFailure(f"无法唯一定位原整族发布（HTTP {error.status}），请人工核对发布记录，勿重放。") from None
                raise
        return group, catalog, publication

    def check():
        group, catalog, publication = snapshot()
        if (group, catalog, publication) != snapshot() or inspect_receipt(args.path) != receipt:
            raise ImportFailure("核对期间目标目录、发布记录或回执发生变化，请重试")
        state = classify(pending, catalog, group["id"])
        if path:
            state = family_state(publication, pending, args.tenant, catalog, state)
        return state, publication

    state, publication = check()
    if path:
        operation = publication["id"]
    if resume is not None and state != "active_match":
        if state not in ("activation_pending", "prepare_pending"):
            raise ImportFailure("当前状态不允许恢复继承族发布，请重新核对")
        response = client.request("POST", "/api/metadata/schema-family-publications/" + operation + "/resume",
                                  etag=resume)
        state, publication = check()
        if state != "active_match" or publication["id"] != operation or response != publication:
            raise ImportFailure("整族恢复结果未确认，请重新只读核对")
    result = {"sha256": receipt["sha256"], "index": pending["index"], "state": state,
              "guidance": GUIDANCE[state]}
    if operation:
        result.update(publicationId=operation, publicationStatus=publication["status"], planETag=pending["planETag"])
    return result


def main(argv=None):
    parser = argparse.ArgumentParser(description="默认只读核对未决步骤，可显式恢复原继承族发布")
    parser.add_argument("--resume-family", metavar="planETag", help="仅恢复回执绑定的原整族操作")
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
