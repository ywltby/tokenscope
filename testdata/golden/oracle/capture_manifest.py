"""Write audit metadata from frozen fixtures, with no Rust or network required.

Run after live adjudication, with the output path absent. This does not
bless any differential or construct approvals; the Go replay tests check
the approval ledger and each immutable file digest.
"""
from hashlib import sha256
import json
from pathlib import Path
import sys

root = Path(__file__).resolve().parent.parent


def file_sha(path):
    if not path.is_file() or path.is_symlink() or not path.resolve().is_relative_to(root):
        raise ValueError(f"Not a plain golden artifact: {path}")
    return sha256(path.read_bytes()).hexdigest()


oracle_files = (
    "oracle/clock.patch",
    "oracle/export_golden_oracle.rs",
    "known_fixes.json",
)
result = {
    "version": 1,
    "rust_baseline": "566b2664c9d74dfe6bc06589093fb8c46b76c0e5",
    "frozen_clock": "2026-11-01T08:30:00Z",
    "default_timezone": "UTC",
    "input_mtime": "2026-01-01T00:00:00Z",
    "oracle_sha256": {name: file_sha(root / name) for name in oracle_files},
    "cases": {},
}
case_root = root / "cases"
for plan in sorted(case_root.rglob("oracle-input.json")):
    input_dir = plan.parent
    if input_dir.name != "input":
        raise ValueError(f"Unexpected plan path: {plan}")
    case = input_dir.parent
    case_entry = {
        "input_sha256": {
            file.relative_to(input_dir).as_posix(): file_sha(file)
            for file in sorted(input_dir.rglob("*"))
            if not file.is_dir() or file.is_symlink()
        },
        "rust_output_sha256": file_sha(case / "rust.json"),
    }
    if (case / "approvals.json").exists():
        case_entry["approvals_sha256"] = file_sha(case / "approvals.json")
    result["cases"][case.relative_to(case_root).as_posix()] = case_entry

out = json.dumps(result, ensure_ascii=False, indent=2, sort_keys=True) + "\n"
if sys.argv[1:] == ["--stdout"]:
    sys.stdout.write(out)
elif not sys.argv[1:]:
    with (root / "manifest.json").open("x", encoding="utf-8", newline="\n") as file:
        file.write(out)
else:
    raise ValueError("Use --stdout to inspect metadata without writing.")
