#!/usr/bin/env python3
"""Print the container tag and optionally require an increase over a Git ref."""

import argparse
from pathlib import Path
import re
import subprocess
import sys


ROOT = Path(__file__).resolve().parents[2]
VERSION_PATTERN = re.compile(r"(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")


def parse_version(contents, source):
    version = contents.strip()
    match = VERSION_PATTERN.fullmatch(version)
    if not match or len(version) > 127:
        raise ValueError(f"{source} must contain a MAJOR.MINOR.PATCH version, such as 0.1.0.")
    return tuple(int(part) for part in match.groups())


def base_version(ref):
    tracked = subprocess.check_output(
        ["git", "ls-tree", "--name-only", ref, "--", "VERSION"], cwd=ROOT, text=True,
    )
    if not tracked:
        return (0, 0, 0)
    contents = subprocess.check_output(["git", "show", f"{ref}:VERSION"], cwd=ROOT, text=True)
    return parse_version(contents, f"{ref}:VERSION")


def format_version(version):
    return ".".join(str(part) for part in version)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", help="Git ref whose VERSION must be lower than this checkout's.")
    args = parser.parse_args()
    version = parse_version((ROOT / "VERSION").read_text(), "VERSION")
    if args.base:
        previous = base_version(args.base)
        if version <= previous:
            raise ValueError(
                f"Increase VERSION above {format_version(previous)}. "
                f"This checkout has {format_version(version)}."
            )
    print(f"v{format_version(version)}")


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError, subprocess.CalledProcessError) as error:
        sys.exit(str(error))
