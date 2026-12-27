"""Wait for the current attempt's native draft probes and select any missed runners."""
import json
import subprocess
import sys
import time

NO_RUNNER = "The job was not acquired by Runner of type hosted even after multiple attempts"


def read_api(path):
    return json.loads(subprocess.check_output(["gh", "api", path], timeout=30))


def missed_runner(job):
    # A person can cancel a queued job before any step runs. Require GitHub's
    # specific failure and allow accompanying capacity notices.
    check = job["check_run_url"].rsplit("/", 1)[-1]
    if not check.isdecimal():
        return False
    annotations = read_api(f"repos/ShaulLavo/mesh/check-runs/{check}/annotations")
    failures = [row for row in annotations if row["annotation_level"] == "failure"]
    return len(failures) == 1 and failures[0]["path"] == ".github" and failures[0]["message"] == NO_RUNNER


def completed_probes(jobs, names):
    probes = {}
    for job in jobs:
        name = job["name"]
        if name not in names:
            continue
        if name in probes:
            raise SystemExit(f"Duplicate job for {name}")
        probes[name] = job
    if probes.keys() == names and all(job["status"] == "completed" for job in probes.values()):
        return probes
    return None


def wait_for_probes(path, names):
    # Jobs may appear after this sibling starts. The workflow bounds the wait.
    while True:
        probes = completed_probes(read_api(path)["jobs"], names)
        if probes is not None:
            return probes
        time.sleep(10)


def unassigned(job):
    if job["conclusion"] == "success":
        return False
    if (job["conclusion"] == "cancelled" and job["runner_id"] == 0
            and job["runner_name"] == "" and job["steps"] == [] and missed_runner(job)):
        return True
    raise SystemExit(f"{job['name']} did not pass and cannot be retried automatically")


def plan(matrix, path):
    # Runner labels and asset names come only from the original release matrix.
    targets = {f"Probe the draft binary ({row['asset']})": row for row in matrix}
    if not targets:
        raise SystemExit("No release probes configured")
    probes = wait_for_probes(path, targets.keys())
    retry = [target for name, target in targets.items() if unassigned(probes[name])]
    if retry:
        return "matrix=" + json.dumps({"include": retry}, separators=(",", ":"))
    return "passed=true"


if __name__ == "__main__":
    print(plan(json.loads(sys.argv[1]), sys.argv[2]))
