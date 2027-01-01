"""Durable, append-only definition migration progress and offline inspection."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import sys

from tools.knowledge_base.client import ImportFailure
from tools.ontology_properties import canonical_uuid


MAX_LINE = 64 * 1024
MAX_EVENTS = 32_000


def require(condition):
    if not condition:
        raise ImportFailure("迁移回执不完整、格式错误或摘要链不一致，请保留原文件并人工核对目标")


def encode(event):
    return json.dumps(event, ensure_ascii=False, sort_keys=True, separators=(",", ":"),
                      allow_nan=False).encode("utf-8")


def line(event, previous):
    checksum = hashlib.sha256(previous.encode("ascii") + encode(event)).hexdigest()
    raw = encode({"event": event, "hash": checksum}) + b"\n"
    require(len(raw) <= MAX_LINE)
    return raw, checksum


class Progress:
    def __init__(self):
        self.plan = None
        self.target = None
        self.total = self.completed = self.count = 0
        self.pending = None
        self.complete = False

    def advance(self, event):
        require(isinstance(event, dict) and not self.complete and self.count < MAX_EVENTS)
        stage = event.get("stage")
        require(isinstance(stage, str) and stage.strip())
        if self.plan is None:
            plan, total = event.get("sha256"), event.get("total")
            require(stage == "start" and isinstance(plan, str) and re.fullmatch("[0-9a-f]{64}", plan))
            require(type(total) is int and 0 <= total <= 1000)
            if "target" in event:
                target = event["target"]
                require(isinstance(target, dict) and set(target) == {"url", "tenant", "category", "groupId", "groupName"})
                require(all(isinstance(value, str) and value.strip() for value in target.values()))
                self.target = target
            self.plan, self.total = plan, total
        elif stage == "family_publication":
            require(self.pending and self.pending["stage"] == "publishing"
                    and "familyETags" in self.pending and "publicationId" not in self.pending
                    and set(event) == {"stage", "publicationId"} and canonical_uuid(event["publicationId"]))
            self.pending.update(event)
        elif stage == "complete":
            require(self.pending is None and self.completed == self.total)
            self.complete = True
        elif stage in ("step", "done"):
            index = event.get("index")
            require(type(index) is int and index == self.completed + 1 <= self.total)
            if stage == "step":
                name, action = event.get("name"), event.get("action")
                require(self.pending is None and isinstance(name, str) and name.strip())
                require(action in ("create", "append"))
                self.pending = dict(index=index, name=name, action=action, stage=stage)
                if "kind" in event:
                    require(event["kind"] in ("schema", "enum", "link"))
                    require(event["kind"] != "link" or action == "create")
                    self.pending["kind"] = event["kind"]
            else:
                require(self.pending and isinstance(event.get("id"), str) and event["id"].strip())
                self.completed += 1
                self.pending = None
        else:
            require(stage != "start" and self.pending is not None)
            self.pending["stage"] = stage
            for key in ("id", "etag"):
                if key in event:
                    require(isinstance(event[key], str) and event[key].strip())
                    if key == "id":
                        require(self.pending.get(key, event[key]) == event[key])
                    self.pending[key] = event[key]
            if "familyETags" in event:
                tags, plan = event["familyETags"], event.get("planETag")
                require(stage == "publishing" and self.pending.get("kind") == "schema"
                        and self.pending["action"] == "append" and isinstance(tags, dict)
                        and 2 <= len(tags) <= 32 and tags.get(event.get("id")) == event.get("etag")
                        and all(isinstance(k, str) and k.strip() for k in tags)
                        and all(isinstance(v, str) and re.fullmatch("[0-9a-f]{64}", v)
                                for v in [plan, *tags.values()]))
                self.pending.update(familyETags=tags, planETag=plan)
        self.count += 1

    def report(self):
        require(self.plan)
        if self.complete:
            guidance = "回执已完结。离线检查不验证目标当前状态。"
        elif self.pending:
            guidance = "步骤结果未确认。先核对目标草稿、发布记录和当前定义，处理未决状态后重新预览，勿直接重放。"
        else:
            guidance = "回执尚未完结。核对已完成步骤和目标当前定义，重新预览剩余差异并使用新的回执路径。"
        return dict(sha256=self.plan, target=self.target, total=self.total, completed=self.completed,
                    complete=self.complete, pending=self.pending, guidance=guidance)


class Receipt:
    def __init__(self, path, checksum, total, *, target=None):
        self.path = Path(path)
        self.plan = checksum
        self.total = total
        self.target = target
        self.previous = ""
        self.progress = Progress()

    def __enter__(self):
        self.stream = self.path.open("xb")
        try:
            self.record(stage="start", sha256=self.plan, total=self.total,
                        **({"target": self.target} if self.target is not None else {}))
        except BaseException:
            self.stream.close()
            raise
        return self.record

    def record(self, **event):
        self.progress.advance(event)
        raw, checksum = line(event, self.previous)
        self.stream.write(raw)
        self.stream.flush()
        os.fsync(self.stream.fileno())
        self.previous = checksum

    def __exit__(self, *exc):
        self.stream.close()


def inspect_receipt(path):
    progress = Progress()
    previous = ""
    with Path(path).open("rb") as stream:
        while raw := stream.readline(MAX_LINE + 1):
            require(len(raw) <= MAX_LINE and raw.endswith(b"\n"))
            data = json.loads(raw.decode("utf-8"))
            require(isinstance(data, dict) and "event" in data)
            expected, previous = line(data["event"], previous)
            require(raw == expected)
            progress.advance(data["event"])
    return progress.report()


def main(argv=None):
    parser = argparse.ArgumentParser(description="离线核对定义迁移回执，不连接目标或重放写入")
    parser.add_argument("path", type=Path)
    try:
        result = inspect_receipt(parser.parse_args(argv).path)
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return 0
    except (ImportFailure, OSError, ValueError, RecursionError):
        print("无法核验迁移回执，请保留原文件并人工核对目标", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
