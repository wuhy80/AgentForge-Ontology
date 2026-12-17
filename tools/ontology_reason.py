"""Expand local N-Triples with bounded OWL 2 RL rules, without dereferencing IRIs."""
import argparse
import io
import json
import logging
import multiprocessing
from pathlib import Path
import sys

import rdflib
from owlrl import OWLRL_Semantics
from rdflib import Graph, Literal, URIRef
from rdflib.namespace import OWL

from tools.knowledge_base.client import ImportFailure
from tools.ontology_check import MAX_GRAPH_BYTES


MAX_INPUT = 10_000
MAX_CLOSURE = 50_000
TIMEOUT = 60


class LimitedGraph(Graph):
    limit = MAX_INPUT

    def add(self, triple):
        super().add(triple)
        if len(self) > self.limit:
            raise ImportFailure(f"图超过 {self.limit:,} 条语句")
        return self


class BoundedRules(OWLRL_Semantics):
    def store_triple(self, triple):
        super().store_triple(triple)
        if len(self.graph) + len(self.added_triples) > MAX_CLOSURE:
            raise ImportFailure("推理图超过 50,000 条语句")

    def add_error(self, message):
        # Engine diagnostics can contain source values.
        raise ImportFailure("OWL RL 引擎检测到不一致，未输出结果")


class Output(io.BytesIO):
    def write(self, data):
        if self.tell() + len(data) > MAX_GRAPH_BYTES:
            raise ImportFailure("推理结果超过 8 MiB")
        return super().write(data)


def expand(graph):
    if not graph or len(graph) > MAX_INPUT:
        raise ImportFailure("输入须含 1 至 10,000 条不同语句")
    if (None, OWL.imports, None) in graph:
        raise ImportFailure("仅处理本地文件，不接受 owl:imports")
    initial = len(graph)
    BoundedRules(graph, axioms=False, daxioms=False).closure()
    # OWL RL can produce generalized triples with literals in subject
    # position. Only standard RDF statements can be written as N-Triples.
    for triple in list(graph):
        if isinstance(triple[0], Literal) or not isinstance(triple[1], URIRef):
            graph.remove(triple)
    stream = Output()
    graph.serialize(destination=stream, format="nt", encoding="utf-8")
    report = {"input": initial, "inferred": len(graph) - initial, "total": len(graph)}
    return report, stream.getvalue()


def worker(files, pipe):
    logging.disable(logging.CRITICAL)
    rdflib.NORMALIZE_LITERALS = False
    try:
        graph, remaining = LimitedGraph(), MAX_GRAPH_BYTES
        for path in files:
            with path.open("rb") as source:
                content = source.read(remaining + 1)
            remaining -= len(content)
            if remaining < 0:
                raise ImportFailure("输入合计超过 8 MiB")
            graph.parse(data=content, format="nt")
        graph.limit = MAX_CLOSURE
        pipe.send(expand(graph))
    except ImportFailure as error:
        pipe.send((None, str(error)))
    except Exception as error:
        pipe.send((None, f"无法完成本地推理（{type(error).__name__}）"))
    finally:
        pipe.close()


def compute(files):
    ctx = multiprocessing.get_context("spawn")
    receiver, sender = ctx.Pipe(duplex=False)
    process = ctx.Process(target=worker, args=(files, sender))
    process.start()
    sender.close()
    try:
        if not receiver.poll(TIMEOUT):
            raise ImportFailure("本地推理超过 60 秒")
        report, result = receiver.recv()
        if report is None:
            raise ImportFailure(result)
        return report, result
    except EOFError:
        raise ImportFailure("推理进程意外退出") from None
    finally:
        receiver.close()
        process.join(timeout=1)
        if process.is_alive():
            process.terminate()
            process.join()
        process.close()


def main():
    parser = argparse.ArgumentParser(description="合并本地 N-Triples 并输出 OWL RL 推理后的完整图")
    parser.add_argument("file", nargs="+", type=Path)
    parser.add_argument("--output", required=True, type=Path)
    args = parser.parse_args()
    try:
        report, result = compute(args.file)
        with args.output.open("xb") as output:
            output.write(result)
        print(json.dumps(report))
    except (ImportFailure, OSError) as error:
        print(str(error) if isinstance(error, ImportFailure) else "无法新建输出文件或启动进程", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
