release-controller
==================

This is part of generating OpenShift release/update payloads. The canonical
documentation for this repo currently lives here:

https://github.com/openshift/release/tree/master/core-services/release-controller

## Verification jobs by Stable payload version

Use the optional `verifyByMinor` field in a Stable stream's
`release.openshift.io/config` annotation to add or replace verification jobs
for a destination release series. Keys use the canonical `major.minor` form
and values use the same job names and definitions as `verify`.

```json
{
  "name": "example-stable",
  "as": "Stable",
  "verify": {
    "patch-upgrade": {
      "prowJob": {"name": "example-stable-patch-upgrade"},
      "upgrade": true,
      "upgradeFrom": "PreviousPatch"
    }
  },
  "verifyByMinor": {
    "7.10": {
      "minor-upgrade": {
        "prowJob": {"name": "example-stable-minor-upgrade"},
        "upgrade": true,
        "upgradeFrom": "PreviousMinor",
        "optional": true
      }
    }
  }
}
```

`7.10.0-rc.1`, `7.10.0` and `7.10.3` all select the `7.10` jobs. A
matching entry replaces the entire job definition wherever the same short job
name exists in shared `verify` or eligible ART-inherited jobs. Shared jobs and
eligible inherited jobs with other names are retained. A matching entry works
with ART inheritance disabled. Each entry's usual `optional` setting controls
whether job failures affect payload acceptance.

Tags outside the configured series and tags that do not parse as semantic
versions use the existing job selection. Omitting `verifyByMinor` also keeps
the existing selection. For an entry using a specific upgrade source, add the
entry once the source release is Accepted. The controller uses the existing
upgrade-source resolution when scheduling the job.

The stream-level config API includes `verifyByMinor` in the complete config
response. Its job-type filters for verification jobs list the shared `verify`
definitions. Payload verification uses the destination tag to select jobs.
The controller records the selected jobs when it creates the ReleasePayload.
Configure the overlay before creating payloads that should use it.

## Building and testing

To build and test changes to this repository, ensure your environment has a KUBECONFIG that points to api.ci and run
`make && ./release-controller --release-namespace ocp --job-namespace ci-release -v=4 --dry-run`

Then navigate to `http://localhost:8080` (plus any relevant path)
