"""Compare SQLite grouping on the same Windows test binary and CPU classes."""
import argparse
import ctypes
import hashlib
import os
from pathlib import Path
import re
import statistics
import struct
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
ORDER = ("default", "performance", "efficiency", "efficiency", "performance", "default")
GROUPED = "BenchmarkSQLiteGroupedAggregate"
SHARED = "BenchmarkSQLiteSharedSumAvg"
CASES = {GROUPED: ("count", "exact"), SHARED: ("dual", "shared")}


def cpu_masks(data, allowed):
    # SYSTEM_CPU_SET_INFORMATION is a variable-size record. The public prefix
    # ends at EfficiencyClass. Windows assigns faster CPUs a higher class.
    classes = {}
    offset = 0
    while offset < len(data):
        size, kind = struct.unpack_from("<II", data, offset)
        if size < 8 or size > len(data)-offset:
            raise ValueError("invalid CPU set information")
        if kind == 0:
            if size < 19:
                raise ValueError("short CPU set record")
            group, index, efficiency = struct.unpack_from("<HB3xB", data, offset+12)
            if group or index >= 64:
                raise ValueError("requires one processor group")
            if allowed & (1 << index):
                classes[efficiency] = classes.get(efficiency, 0) | (1 << index)
        offset += size
    if len(classes) != 2:
        raise ValueError("requires two available CPU efficiency classes")
    return {"default": allowed, "performance": classes[max(classes)], "efficiency": classes[min(classes)]}


def samples(output, benchmark=GROUPED):
    values = {case: [] for case in CASES[benchmark]}
    for case, nanos in re.findall(
            rf"^{benchmark}/({'|'.join(values)})(?:-1)?\s+5\s+(\d+) ns/op\b", output, re.M):
        values[case].append(int(nanos)/1_000_000)
    if any(len(batch) != 3 for batch in values.values()) or "PASS" not in output.splitlines():
        raise ValueError("expected three five-iteration means per case with GOMAXPROCS=1")
    return values


def measure(exe, env, benchmark=GROUPED):
    api = ctypes.WinDLL("kernel32", use_last_error=True)
    current = ctypes.c_void_p(-1)
    allowed, system = ctypes.c_size_t(), ctypes.c_size_t()
    size = ctypes.c_uint()
    api.GetSystemCpuSetInformation(None, 0, ctypes.byref(size), None, 0)
    data = ctypes.create_string_buffer(size.value)
    if (not api.GetSystemCpuSetInformation(data, size, ctypes.byref(size), None, 0)
            or not api.GetProcessAffinityMask(current, ctypes.byref(allowed), ctypes.byref(system))):
        raise ctypes.WinError(ctypes.get_last_error())
    masks = cpu_masks(data.raw[:size.value], allowed.value)
    print("logical CPU masks", {key: hex(mask) for key, mask in masks.items()})
    results = {(mode, case): [] for mode in masks for case in CASES[benchmark]}
    for mode in ORDER + ORDER:
        # A dedicated Python process passes its affinity to the benchmark.
        # Never change system power settings or the caller's affinity.
        if not api.SetProcessAffinityMask(current, ctypes.c_size_t(masks[mode])):
            raise ctypes.WinError(ctypes.get_last_error())
        try:
            output = subprocess.check_output(
                [str(exe), "-test.run=^$", f"-test.bench=^{benchmark}$",
                 "-test.benchtime=5x", "-test.count=3"], env=env, cwd=ROOT/"services/data",
                encoding="utf-8", timeout=90)
        finally:
            if not api.SetProcessAffinityMask(current, allowed):
                raise ctypes.WinError(ctypes.get_last_error())
        if benchmark == SHARED:
            for line in output.splitlines():
                if line.startswith(benchmark+"/"):
                    print(mode, line, flush=True)
        for case, values in samples(output, benchmark).items():
            print(mode, case, "ms", *values, flush=True)
            results[mode, case].extend(values)
    for (mode, case), values in results.items():
        print(f"{mode} {case} n={len(values)} min={min(values):.2f} "
              f"median={statistics.median(values):.2f} max={max(values):.2f} ms")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--compare-sum-avg", action="store_true",
                        help="Compare separate and shared SUM/AVG with the same rows and SQL grouping.")
    args = parser.parse_args()
    if sys.platform != "win32" or ctypes.sizeof(ctypes.c_void_p) != 8:
        sys.exit("requires 64-bit Windows and 64-bit Python")
    env = {k: v for k, v in os.environ.items()
           if not k.upper().endswith("DSN") and not k.upper().startswith(("ONTOLOGY_", "GOFLAGS"))}
    env["GOWORK"] = "off"
    with tempfile.TemporaryDirectory() as directory:
        exe = Path(directory)/"sqlite.test.exe"
        subprocess.run(["go", "-C", "services/data", "version"], env=env, cwd=ROOT, check=True)
        subprocess.run(["go", "-C", "services/data", "test", "-c", "-o", str(exe), "."],
                       cwd=ROOT, env=env, check=True)
        print("SHA-256", hashlib.sha256(exe.read_bytes()).hexdigest())
        measure(exe, {**env, "GOMAXPROCS": "1"}, SHARED if args.compare_sum_avg else GROUPED)


if __name__ == "__main__":
    main()
