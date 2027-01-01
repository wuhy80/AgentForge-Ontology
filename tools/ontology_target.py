"""Read one authorized target catalog snapshot through the metadata API."""
from urllib.parse import urlencode

from tools.knowledge_base.client import ImportFailure


KINDS = ("schema", "enum", "link", "action", "function")
PAGE_SIZE = 50
MAX_ITEMS = 1000


def _text(value):
    return isinstance(value, str) and bool(value.strip())


def _directory(client, tenant, category=None, view=None):
    resource = "definitions" if view else ("groups" if category is not None else "categories")
    path = "/api/metadata/" + resource
    filters = {"categoryId": category} if category is not None else {}
    if view:
        filters["view"] = view
    statuses = ("draft",) if view == "draft" else ("active", "disabled")
    records = {}
    after = ""
    while True:
        query = urlencode({**filters, "limit": PAGE_SIZE, "after": after})
        page = client.request("GET", path + "?" + query)
        if (not isinstance(page, dict) or not isinstance(page.get("data"), list)
                or not isinstance(page.get("hasMore"), bool)
                or len(page["data"]) > PAGE_SIZE or (after and not page["data"])):
            raise ImportFailure("目标目录分页响应不完整或超出页大小")
        for record in page["data"]:
            if not isinstance(record, dict):
                raise ImportFailure("目标目录记录格式错误")
            item = record.get("definition") if view else record
            if (not isinstance(item, dict) or item.get("tenantId") != tenant
                    or not _text(item.get("name")) or not _text(item.get("id"))
                    or item["id"] <= after):
                raise ImportFailure("目标目录记录不完整、重复、乱序或租户不符")
            if view:
                kind = item.get("kind")
                if (item.get("categoryId") != category or not _text(item.get("groupId"))
                        or kind not in KINDS or not isinstance(item.get(kind), dict)
                        or record.get("status") not in statuses or not _text(record.get("etag"))):
                    raise ImportFailure("目标定义不完整或不属于指定分类和视图")
                # A Go nil slice is encoded as null on a fieldless abstract schema.
                if (kind == "schema" and item[kind].get("abstract") is True
                        and "properties" in item[kind] and item[kind]["properties"] is None):
                    item[kind]["properties"] = []
            elif item.get("categoryId", "") != (category or ""):
                raise ImportFailure("目标分类或分组不属于指定目录")
            after = item["id"]
            records[after] = record
            if len(records) > MAX_ITEMS:
                raise ImportFailure("目标单个目录超过 1,000 项")
        if page.get("nextCursor") != (after if page["hasMore"] else "") or (page["hasMore"] and not after):
            raise ImportFailure("目标目录续页游标异常")
        if not page["hasMore"]:
            return records


def read_group(client, tenant, category, group):
    result = _directory(client, tenant, category).get(group)
    if result is None:
        raise ImportFailure("目标分组不存在或不可见")
    return result


def read_target(client, tenant, category):
    """Return visible records only. The API may filter individual definitions."""
    if not _text(tenant) or not _text(category):
        raise ImportFailure("必须指定目标租户和分类 ID")
    target = _directory(client, tenant).get(category)
    if target is None:
        raise ImportFailure("目标分类不存在或不可见")
    current = _directory(client, tenant, category, "current")
    drafts = _directory(client, tenant, category, "draft")
    for key in current.keys() & drafts.keys():
        if current[key]["definition"]["kind"] != drafts[key]["definition"]["kind"]:
            raise ImportFailure("目标当前定义与草稿类型不一致")
    return {"category": target, "current": current, "drafts": drafts}
