import json
import sys

path = sys.argv[1] if len(sys.argv) > 1 else "out/report.json"
report = json.load(open(path, encoding="utf-8"))
wanted = sys.argv[2:] or None
for case in report["cases"]:
    if wanted and case["id"] not in wanted:
        continue
    print("=" * 30, case["id"], case["verdict"])
    print("DIFFS:", json.dumps(case.get("differences"), indent=1)[:3000])
    print("PROBLEMS:", case.get("problems"))
    for side in ("python", "go"):
        print(side.upper(), "->", json.dumps(case["results"][side]["json"])[:900])
    if case.get("effect_differences"):
        print("EFFECT DIFFS:", json.dumps(case["effect_differences"], indent=1)[:2500])
