import json
import sqlite3
import sys
from pathlib import Path

work = Path(sys.argv[1] if len(sys.argv) > 1 else "out/work")
go = json.loads((work / "go-previews.json").read_text())
print("== go rows ==")
for key, row in sorted(go["previews"].items()):
    print(key, row["status"], "created", row["created_at"], "expires", row["expires_at"],
          "updated", row["updated_at"], "error", json.dumps(row.get("error_json"))[:120])

print("== python rows ==")
conn = sqlite3.connect(work / "python-previews.db")
conn.row_factory = sqlite3.Row
for row in conn.execute("select preview_id,status,created_at,expires_at,updated_at,error_json from previews order by created_at"):
    print(row["preview_id"], row["status"], "created", row["created_at"], "expires", row["expires_at"],
          "updated", row["updated_at"], "error", (row["error_json"] or "")[:120])
conn.close()
