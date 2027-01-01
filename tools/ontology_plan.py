"""Read-only migration preview over validated, name-keyed export projections."""
from graphlib import CycleError, TopologicalSorter

from tools.knowledge_base.client import ImportFailure
from tools.ontology_composition import composition_depths
from tools.ontology_plan_checks import check_additions


def dependencies(item):
    if item["kind"] == "schema":
        names = [item.get("parent"), *(field.get("enum") for field in item["fields"].values())]
    elif item["kind"] == "link":
        names = [item["source"], item["target"], item.get("context")]
    else:
        names = []
    return {value.casefold() for value in names if value}


def classify(item, old):
    if old is None:
        if item.get("context") and not item.get("topology"):
            return "review", ["旧导出缺少上下文关系的拓扑或基数，请重新导出。"]
        return "create", []
    if item["kind"] != old["kind"]:
        return "blocked", ["目标已有同名的其他类型定义。"]
    if item["kind"] == "schema" and item.get("abstract", False) != old.get("abstract", False):
        return "review", ["来源与目标抽象性质不同，请核对旧图是否缺少抽象标记。"]
    if item == old:
        return None, []
    # Only a strict superset with identical existing members qualifies.
    collection = {"schema": "fields", "enum": "options"}.get(item["kind"])
    reasons = []
    if collection:
        before, after = old[collection], item[collection]
        label = "字段" if collection == "fields" else "枚举编码"
        if before.keys() - after.keys():
            reasons.append(f"目标有来源未包含的{label}，请核对可见范围或改名情况。")
        if any(before[key] != after[key] for key in before.keys() & after.keys()):
            reasons.append(f"已有{label}的内容发生变化，请核对绑定和存量数据。")
        if {**item, collection: before} != old:
            reasons.append("名称、说明或继承关系发生变化，请核对目标定义。")
        if not reasons:
            return "append", []
    else:
        reasons.append("已有关系发生变化，请核对端点、属性、约束和存量关系。")
    return "review", reasons


def compositions(catalog):
    return {key: {"sourceSchemaId": value["source"].casefold(),
                  "targetSchemaId": value["target"].casefold(),
                  "requiredOwner": value.get("requiredOwner") == "true"}
            for key, value in catalog.items() if value.get("composition") == "true"}


def preview(source, target, *, blockers=None):
    """Order candidates deterministically, including dependencies already in the target."""
    issues = check_additions(source, target)
    for key, reasons in (blockers or {}).items():
        issues.setdefault(key, []).extend(reasons)
    refs = {key: dependencies(item) for key, item in source.items()}
    if any(not required <= source.keys() for required in refs.values()):
        raise ImportFailure("来源定义引用不完整")
    # Keep target-only composition edges. Two valid forests may together
    # remove the last possible root, even when no name collides.
    incoming = compositions(source)
    depths = {}
    additions = {k: v for k, v in incoming.items() if k not in target}
    try:
        depths = composition_depths((compositions(target) | additions).values())
    except ImportFailure as error:
        for key in additions:
            issues.setdefault(key, []).append(str(error))

    # Finish all models before relationships. Within composition links,
    # use root distance rather than lexical order, as in the import planner.
    levels = {}
    try:
        for key in TopologicalSorter(refs).static_order():
            levels[key] = 1 + max((levels[dep] for dep in refs[key]), default=-1)
    except CycleError as error:
        raise ImportFailure("定义依赖存在环，无法排序") from error

    def order(key):
        if key in incoming:
            return 3, depths.get(incoming[key]["sourceSchemaId"], 0), key
        return {"enum": 0, "schema": 1, "link": 2}[source[key]["kind"]], levels[key], key

    steps, pending = [], set()
    for key in sorted(source, key=order):
        item, old = source[key], target.get(key)
        action, reasons = classify(item, old)
        reasons.extend(sorted(set(issues.get(key, []))))
        for dep in sorted(refs[key] & pending):
            reasons.append(f"依赖「{source[dep]['name']}」尚未通过冲突检查或需人工复核。")
        if issues.get(key) or not refs[key].isdisjoint(pending):
            action = "blocked"
        if not action:
            continue
        if action in ("blocked", "review"):
            pending.add(key)
        step = {"name": item["name"], "kind": item["kind"], "action": action,
                "dependsOn": [source[k]["name"] for k in sorted(refs[key])], "reasons": reasons}
        if action == "create":
            step["definition"] = item
        elif action == "append":
            field = "fields" if item["kind"] == "schema" else "options"
            step["add"] = [item[field][k]["name"] if field == "fields" else k
                           for k in sorted(item[field].keys() - old[field].keys())]
        steps.append(step)
    return {"previewOnly": True, "steps": steps, "blocked": bool(pending),
            "preserve": [target[k]["name"] for k in sorted(target.keys() - source.keys())]}
