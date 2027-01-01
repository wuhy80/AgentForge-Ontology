"""Check additions against the union of two validated ontology_diff catalogs."""
from collections import defaultdict

from tools.knowledge_base.client import ImportFailure
from tools.ontology_import import name


def check_additions(source, target):
    """Return blockers on the source definitions responsible for each addition.

    Preserve target-only fields, options and descendants. Changes to an existing
    parent or definition kind are handled separately, never simulated as additions.
    """
    errors = defaultdict(set)
    schemas = {key: item for key, item in target.items() if item["kind"] == "schema"}
    new_models = set()
    additions = {}
    for key, item in source.items():
        current = target.get(key)
        kind = item["kind"]
        if current and current["kind"] != kind:
            continue
        if kind == "enum":
            options = item["options"]
            retained = current["options"] if current else {}
            added = options.keys() - retained.keys()
            if not current or added:
                if not 1 <= len(retained) + len(added) <= 1024:
                    errors[key].add("合并后枚举值数量须为 1 至 1024")
                # Codes are case-sensitive. Distinct codes may share a label.
                if any(not code or code != code.strip() or len(code.encode()) > 128 for code in added):
                    errors[key].add("新增枚举编码为空、含首尾空白或超过 128 字节")
            for code, option in options.items():
                if option != retained.get(code):
                    try:
                        name(option["name"])
                    except ImportFailure:
                        errors[key].add("枚举标签须为 1 至 128 个字符，且不能包含控制字符")
        elif kind == "schema":
            if not current:
                schemas[key] = item
                new_models.add(key)
            fields = item["fields"].keys() - (current["fields"].keys() if current else set())
            if fields:
                additions[key] = fields
        elif kind == "link" and not current:
            for label in ("forwardLabel", "reverseLabel"):
                if label not in item:
                    continue  # Required labels are checked by check_graph.
                try:
                    name(item[label])
                except ImportFailure:
                    errors[key].add("关系正反向名称须为 1 至 128 个字符，且不能包含控制字符")

    families = defaultdict(set)
    for key, item in schemas.items():
        chain = [key]
        while schemas[chain[-1]].get("parent"):
            if len(chain) == 9:
                if key in new_models:
                    errors[key].add("合并后模型超过 8 层祖先")
                break
            parent = schemas[chain[-1]]["parent"].casefold()
            if parent not in schemas or parent in chain:
                # The original graphs are closed. A missing parent in the
                # merged view means an incompatible target definition kind.
                for owner in new_models.intersection(chain):
                    errors[owner].add(f"无法解析继承链中的父模型「{schemas[chain[-1]]['parent']}」")
                break
            chain.append(parent)
        else:
            families[chain[-1]].add(key)
            contributors = additions.keys() & set(chain)
            if key not in new_models and not contributors:
                continue
            # Existing descendants can be affected even if the source export
            # did not contain them. A new leaf cannot invalidate its parent.
            owners = {key} if key in new_models else contributors
            effective = set()
            for model in chain:
                fields = schemas[model]["fields"].keys() | additions.get(model, set())
                for field in effective & fields:
                    for owner in owners:
                        if key in new_models or field in additions[owner]:
                            errors[owner].add(f"模型「{item['name']}」有效属性「{field}」重名")
                effective.update(fields)
            minimum = 0 if item.get("abstract") else 1
            if not minimum <= len(effective) <= 128:
                for owner in owners:
                    errors[owner].add(f"模型「{item['name']}」合并后须有 {minimum} 至 128 个有效属性")

    for root, members in families.items():
        if len(members) > 32:
            for key in new_models & members:
                errors[key].add(f"合并后「{schemas[root]['name']}」继承族超过 32 个模型")
    return {key: sorted(errors[key]) for key in sorted(errors)}
