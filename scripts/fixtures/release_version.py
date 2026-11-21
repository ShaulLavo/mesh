"""Choose the next version from the reservations visible to this caller."""
import pathlib
import re
import sys

STABLE = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")


def parts(tag):
    match = STABLE.fullmatch(tag)
    return tuple(map(int, match.groups())) if match else None


def version(source, latest, tags, drafts=()):
    baseline = parts(latest)
    if baseline is None:
        raise ValueError("release reservation: latest version is not stable semver")
    reservations = {}
    for line in drafts:
        tag, target = line.split("\t", 1)
        parsed = parts(tag)
        if parsed is not None:
            reservations[parsed] = target
    for line in tags:
        tag, peeled, direct = line.split("\t")
        parsed = parts(tag)
        if parsed is not None:
            reservations[parsed] = peeled or direct
    owned = [tag for tag, target in reservations.items() if tag > baseline and target == source]
    candidate = min(owned) if owned else (baseline[0], baseline[1], baseline[2] + 1)
    while candidate in reservations and reservations[candidate] != source:
        candidate = (candidate[0], candidate[1], candidate[2] + 1)
    major, minor, patch = candidate
    return f"v{major}.{minor}.{patch}"


if __name__ == "__main__":
    source, latest, directory = sys.argv[1:]
    directory = pathlib.Path(directory)
    print(version(source, latest, (directory / "tags.tsv").read_text().splitlines(),
                  (directory / "drafts.tsv").read_text().splitlines()))
