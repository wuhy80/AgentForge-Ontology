"""Publish one new enum or append values to a reviewed active enum."""
from copy import deepcopy
from urllib.parse import quote

from tools.knowledge_base.client import ImportFailure


ROOT = "/api/metadata/definitions"


def enum_payload(tenant, category, group, item, current):
    """Preserve the target's identity, location, value order and retired codes."""
    if item["kind"] != "enum":
        raise ImportFailure("仅支持枚举创建和追加")
    options = item["options"]
    if current is None:
        if not group:
            raise ImportFailure("创建枚举须指定目标分组")
        payload = dict(kind="enum", categoryId=category, groupId=group, name=item["name"], enum={"values": []})
        if item.get("description"):
            payload["description"] = item["description"]
    else:
        payload = deepcopy(current["definition"])
        if (current["status"] != "active" or not current["etag"] or not payload["id"]
                or payload["tenantId"] != tenant or payload["categoryId"] != category
                or not payload["groupId"] or payload["kind"] != "enum"
                or payload["name"] != item["name"]
                or payload.get("description", "") != item.get("description", "")):
            raise ImportFailure("追加枚举的当前定义与计划不一致")
    values = payload["enum"]["values"]
    retained = set()
    for value in values:
        code = value["code"]
        if code in retained:
            raise ImportFailure("目标枚举编码重复")
        retained.add(code)
        if value.get("deprecated"):
            if code in options:
                raise ImportFailure("不能复用退役枚举编码")
        elif code not in options or value["label"] != options[code]["name"]:
            raise ImportFailure("不能删除或修改已有枚举值")
    added = options.keys() - retained
    if not added or len(values) + len(added) > 1024:
        raise ImportFailure("缺少新增枚举值或含退役编码的总数超过 1024")
    if any(option.get("description") for option in options.values()):
        raise ImportFailure("枚举值说明无法写入目标定义")
    for code in sorted(added):
        if not code or code.strip() != code or len(code.encode()) > 128:
            raise ImportFailure("新增枚举编码无效")
        values.append({"code": code, "label": options[code]["name"]})
    return payload


def publish_enum(client, tenant, category, group, item, current, record):
    payload = enum_payload(tenant, category, group, item, current)
    return publish_definition(client, tenant, payload, current, record, lambda statements: not statements)


def publish_definition(client, tenant, payload, current, record, accept_statements, *, resolve_active=None):
    """Save exactly one reviewed payload and guard publication with the draft ETag."""
    title = payload["name"]
    if current is None:
        record(stage="creating", name=title)
        draft = client.request("POST", ROOT, payload)
    else:
        record(stage="updating", name=title, id=payload["id"], etag=current["etag"])
        path = ROOT + "/" + quote(payload["id"], safe="")
        draft = client.request("PUT", path + "/draft", payload, etag=current["etag"])
    identity = draft["definition"]["id"]
    etag = draft["etag"]
    expected = payload if current is not None else dict(payload, id=identity, tenantId=tenant)
    if (not isinstance(identity, str) or not identity.strip() or not isinstance(etag, str) or not etag.strip()
            or draft["status"] != "draft" or draft["definition"] != expected
            or current is not None and etag == current["etag"]):
        raise ImportFailure("定义草稿与计划不一致，未发起发布")
    record(stage="draft", name=title, id=identity, etag=etag)
    path = ROOT + "/" + quote(identity, safe="")
    preview = client.request("POST", path + "/preview")
    if (preview["status"] != "preview" or preview.get("fieldRetirement")
            or not accept_statements(preview.get("statements", []))):
        raise ImportFailure("定义预览结果异常，未发起发布")
    record(stage="publishing", name=title, id=identity, etag=etag)
    result = client.request("POST", path + "/publish", etag=etag)
    if result["status"] != "succeeded" or result["tenantId"] != tenant or result["definitionId"] != identity:
        raise ImportFailure("定义发布未确认，请核对回执")
    active = client.request("GET", path)
    resolved = resolve_active(expected) if resolve_active else expected
    if active["status"] != "active" or active["etag"] != etag or active["definition"] != resolved:
        raise ImportFailure("发布后定义与草稿不一致，请核对回执")
    record(stage="active", name=title, id=identity, etag=etag)
    # Subsequent steps compare against the directory, which returns stored definitions.
    return dict(active, definition=expected)
