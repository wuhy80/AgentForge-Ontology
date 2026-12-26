import json
from pathlib import Path
import sqlite3
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest

import sqlite_schema


class SQLiteSchemaTest(unittest.TestCase):
    def setUp(self):
        temp = TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.path = Path(temp.name) / "快照 #1.db"
        db = sqlite3.connect(self.path)
        db.executescript("""
            CREATE TABLE "客户'记录" (编号 INTEGER PRIMARY KEY, 姓名 TEXT NOT NULL, 次数 INT);
            INSERT INTO "客户'记录" VALUES (1, '不应出现在输出的业务值', 2);
            CREATE VIEW v AS SELECT * FROM "客户'记录";
        """)
        db.close()

    def cli(self, command, *params):
        return subprocess.run([sys.executable, sqlite_schema.__file__, command,
                               self.path, *params], capture_output=True)

    def test_cli(self):
        original = self.path.read_bytes()
        self.assertEqual(json.loads(self.cli("list").stdout), ["客户'记录"])
        result = self.cli("draft", "客户'记录", "cat", "group", "--name", "客户")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotIn("不应出现在输出的业务值", result.stdout.decode())
        payload = json.loads(result.stdout)
        self.assertEqual(payload["name"], "客户")
        self.assertEqual(payload["categoryId"], "cat")
        schema = payload["schema"]
        self.assertEqual(schema["mode"], "schema_2_db")
        self.assertNotIn("storageBinding", schema)
        primary, text, count = schema["properties"]
        self.assertTrue(schema["indexes"][0]["unique"])
        self.assertEqual(schema["indexes"][0]["fieldIds"], [primary["id"]])
        self.assertTrue(primary["required"])
        self.assertEqual(text["dataType"], "text")
        self.assertFalse(text["nullable"])
        self.assertEqual(count["dataType"], "int64")
        self.assertTrue(count["nullable"])
        self.assertEqual(original, self.path.read_bytes())

    def test_reject_unsupported(self):
        db = sqlite3.connect(":memory:")
        self.addCleanup(db.close)
        for definition in ("x REAL", "x BLOB", "x INT CHECK(x>0)", "x TEXT DEFAULT 'a'",
                           "x INTEGER PRIMARY KEY AUTOINCREMENT", "x INTEGER UNIQUE",
                           "x TEXT COLLATE NOCASE", "x INT REFERENCES t(x)",
                           "x INT, y INT AS (x+1)", "x INT, y INT, PRIMARY KEY(x,y)",
                           "x INT, y INT, PRIMARY KEY(x DESC)", "x TEXT PRIMARY KEY"):
            with self.subTest(definition=definition):
                db.execute(f"CREATE TABLE t ({definition})")
                with self.assertRaises(ValueError):
                    sqlite_schema.draft(db, "t", "cat", "group")
                db.execute("DROP TABLE t")

    def test_snapshot(self):
        db = sqlite_schema.snapshot(self.path)
        self.addCleanup(db.close)
        with self.assertRaises(sqlite3.OperationalError):
            db.execute("CREATE TABLE forbidden(x INT)")
        for table in ("sqlite_schema", "v", "missing"):
            with self.assertRaises(ValueError):
                sqlite_schema.draft(db, table, "cat", "group")
        missing = self.path.with_suffix(".missing")
        with self.assertRaises(FileNotFoundError):
            sqlite_schema.snapshot(missing)
        self.assertFalse(missing.exists())
        Path(str(self.path) + "-wal").touch()
        self.assertNotEqual(self.cli("list").returncode, 0)


if __name__ == "__main__":
    unittest.main()
