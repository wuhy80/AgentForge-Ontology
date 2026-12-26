from importlib.util import module_from_spec, spec_from_file_location
from pathlib import Path
import struct
import unittest

spec = spec_from_file_location("sqlite_benchmark", Path(__file__).with_name("benchmark_sqlite_windows.py"))
bench = module_from_spec(spec)
spec.loader.exec_module(bench)


def record(index, efficiency, group=0):
    return struct.pack("<IIIHB3xB13x", 32, 0, index, group, index, efficiency)


class SQLiteBenchmarkTest(unittest.TestCase):
    def test_masks_respect_allowed_processors_and_windows_classes(self):
        data = record(0, 0) + record(1, 2) + record(2, 0) + record(3, 2)
        self.assertEqual(bench.cpu_masks(data, 0b0111),
                         {"default": 7, "performance": 2, "efficiency": 5})
        for bad in (record(0, 1), record(0, 1, 1), data[:-1], bytes(32)):
            with self.assertRaises(ValueError):
                bench.cpu_masks(bad, 15)

    def test_shared_grouping_requires_both_implementations(self):
        lines = [f"BenchmarkSQLiteSharedSumAvg/{case} 5 1000000 ns/op 4100 B/op 100 allocs/op"
                 for case in ("dual", "shared") for _ in range(3)]
        output = "\n".join(lines + ["PASS"])
        self.assertEqual(bench.samples(output, bench.SHARED), {"dual": [1]*3, "shared": [1]*3})
        with self.assertRaises(ValueError):
            bench.samples(output)
        with self.assertRaises(ValueError):
            bench.samples(output.replace("/shared", "/dual"), bench.SHARED)

    def test_only_complete_single_processor_runs_are_counted(self):
        lines = [f"BenchmarkSQLiteGroupedAggregate/{case}  5  {ms}000000 ns/op"
                 for case in ("count", "exact") for ms in (18, 19, 20)]
        output = "\n".join(lines + ["PASS"])
        self.assertEqual(bench.samples(output)["exact"], [18, 19, 20])
        for bad in (output.replace("PASS", "FAIL"), output.replace("exact ", "exact-8 "),
                    output.replace("  5 ", "  2 "), output.split("\n", 1)[1]):
            with self.assertRaises(ValueError):
                bench.samples(bad)
