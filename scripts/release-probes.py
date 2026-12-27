"""Select only unassigned draft probes from one GitHub Actions attempt."""
import json
import sys


def unassigned(jobs, target):
    name = f"Probe the draft binary ({target['asset']})"
    matches = [job for job in jobs if job["name"] == name]
    if len(matches) != 1 or matches[0]["status"] != "completed":
        raise SystemExit(f"{name} has no unique completed job in this attempt")
    job = matches[0]
    if job["conclusion"] == "success":
        return False
    if (job["conclusion"] == "cancelled" and job["runner_id"] == 0
            and job["runner_name"] == "" and job["steps"] == []):
        return True
    raise SystemExit(f"{name} did not pass and cannot be retried automatically")


if __name__ == "__main__":
    # Runner labels and asset names come only from the original release matrix.
    targets = json.loads(sys.argv[1])
    attempt = json.load(sys.stdin)
    retry = [target for target in targets if unassigned(attempt["jobs"], target)]
    if not retry:
        raise SystemExit("No unassigned draft probes in this attempt")
    print(json.dumps({"include": retry}, separators=(",", ":")))
