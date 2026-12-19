"""Configure the Playwright-only S3 fixture in an isolated database."""
import os
import sqlite3
from pathlib import Path

root = Path(os.environ["DATA_DIR"])
root.mkdir(parents=True, exist_ok=True)
with sqlite3.connect(root / "bijin.db") as db:
    db.execute("""CREATE TABLE IF NOT EXISTS storages (
        id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, endpoint TEXT NOT NULL,
        region TEXT NOT NULL, bucket TEXT NOT NULL, prefix TEXT NOT NULL,
        access_key TEXT NOT NULL, secret_key TEXT NOT NULL, addressing TEXT NOT NULL,
        list_v1 INTEGER NOT NULL, direct_original INTEGER NOT NULL, public_endpoint TEXT NOT NULL
    )""")
    db.execute("""INSERT OR IGNORE INTO storages VALUES
        (1,'测试图库','http://127.0.0.1:18093','us-east-1','gallery','','test-ak','test-sk','path',0,1,'')""")
