---
name: Harvest Release
about: Use this template for a new Harvest release
title: 'Release [version] (like 23.02.0)'
labels: release
---

### The week before the release

- [ ] Ensure CI is green
- [ ] Create release branch from main to freeze commits, like so:
```bash
RELEASE=23.02.0
git fetch origin
git checkout origin/HEAD
git switch --create release/$RELEASE
git push origin release/$RELEASE
```
- [ ] Set the Helm chart version on the release branch. The chart version is the Harvest version, and the Kubernetes docs pin it in every `helm` command. On the day of the release, Jenkins fails before publishing anything if `Chart.yaml` or the docs name another version.
```bash
OLD=$(grep -m1 -oE -e '--version [0-9][0-9A-Za-z.+-]*' docs/install/k8.md | cut -d' ' -f2)
: "${OLD:?no chart --version pin found in docs/install/k8.md}"
perl -pi -e "s/^version:.*/version: $RELEASE/; s/^appVersion:.*/appVersion: \"$RELEASE-1\"/" deploy/helm/harvest/Chart.yaml
perl -pi -e "s/\Q$OLD\E/$RELEASE/g" docs/install/k8.md deploy/helm/harvest/README.md
git diff
git commit -am "chore: set Helm chart version to $RELEASE"
git push origin release/$RELEASE
```
- [ ] If any changes are made in the [harvest autosupport](https://github.com/NetApp/harvest-private/tree/main/harvest-asup) repository, please update the harvest-metrics repository `main` branch with the latest `asup_linux_amd64` binary. This binary can be generated using Jenkins with the following parameters:

| Field                       | Value           |
|-----------------------------|-----------------|
| VERSION                     | 23.02.0         |
| RELEASE                     | 1               |
| BRANCH                      | release/23.02.0 |
| ASUP_MAKE_TARGET            | production      |
| DOCKER_PUBLISH              | false           |
| RUN_TEST                    | true            |
| OVERWRITE_DOCKER_LATEST_TAG | false           |

- [ ] Create a release branch for the harvest-metrics repo like so:
```bash
RELEASE=23.02.0
git clone https://github.com/NetApp/harvest-metrics.git
cd harvest-metrics
git checkout origin/HEAD
git switch --create release/$RELEASE
git push origin release/$RELEASE
```
- [ ] Ensure all issues for the release are tagged with `status/testme` and unassigned. Use `gh` or the GitHub UI to do this.
- [ ] Use the release [issue burn down list](https://github.com/NetApp/harvest/issues?q=is%3Aissue%20label%3Astatus%2Ftestme%2Cstatus%2Fopen%20-label%3Astatus%2Fdone%20sort%3Acreated-asc%20) to verify issues are fixed. Move `status/testme` issues to `status/open` or `status/done`
- [ ] Ensure that the release is validated against NABox.
- [ ] Ensure that the release is validated against FSX.
- [ ] Ensure that the release is validated against AFX.
- [ ] Ensure that the release is validated against [ASA.r2](https://netapp.github.io/harvest/nightly/asar2/).
- [ ] Use [Jenkins](https://github.com/NetApp/harvest-private/wiki/Release-Checklist#jenkins) to create release artifacts for test machines
- [ ] Create changelog
  - [ ] [Draft a new release](https://github.com/NetApp/harvest/releases). Use `v$RELEASE` for the tag and pick the release/$RELEASE branch. Click the `Generate release notes` button and double check, at the bottom of the release notes, that the commits are across the correct range. For example: `https://github.com/NetApp/harvest/compare/v22.11.1...v23.02.0`
  - [ ] Copy/paste the generated release notes and save them in a file `pbpaste > ghrn_$RELEASE.md`
  - [ ] Generate draft release highlights by executing `go run pkg/changelog/main.go new`. This will create a file named `releaseHighlights_$RELEASE.md`. Edit that file to add content ([example content](https://github.com/NetApp/harvest/blob/main/CHANGELOG.md#23020--2023-02-21))
    - [ ] Ensure all notable features are highlighted
    - [ ] Ensure any breaking changes are highlighted
    - [ ] Ensure any deprecations are highlighted
  - [ ] Generate changelog by running 
```bash
go run pkg/changelog/main.go --title $RELEASE --highlights releaseHighlights_$RELEASE.md -r ghrn_$RELEASE.md | pbcopy
```
  - [ ] Open a PR against the release branch with the generated release notes for review
  - [ ] PR approval

#### Update Metrics Documentation
```bash
bin/harvest generate metrics --poller POLLERNAME
```
- [ ] Make sure docs look good and open a PR for review with `docs/ontap-metrics.md`, `docs/storagegrid-metrics.md`, `docs/cisco-switch-metrics.md`, `docs/arista-switch-metrics.md`, `docs/eseries-metrics.md` and `mcp/metadata/*_metrics.json` changes

### The day of the release

- [ ] Create a new build from [Jenkins](http://harvest-ci.rtp.openenglab.netapp.com:8080/job/harvest2_0/job/BuildHarvestArtifacts/) ([details](https://github.com/NetApp/harvest-private/wiki/Release-Checklist#jenkins))
  - [ ] Click `Build with Parameters` and fill in the appropriate fields. Here's an example, where `RELEASE=23.02.0`

| Field                       | Value           |
|-----------------------------|-----------------|
| VERSION                     | 23.02.0         |
| RELEASE                     | 1               |
| BRANCH                      | release/23.02.0 |
| ASUP_MAKE_TARGET            | production      |
| DOCKER_PUBLISH              | true            |
| RUN_TEST                    | true            |
| OVERWRITE_DOCKER_LATEST_TAG | true            |

- [ ] [Draft a new release](https://github.com/NetApp/harvest/releases). Use `v$RELEASE` for the tag and pick the release/$RELEASE branch.
- [ ] Type `$RELEASE` in the `Release title` text input 
- [ ] Open the `CHANGELOG.md` file, copy the single $RELEASE section at the top, and paste into the release notes text area. 
- [ ] Ensure the `Set as the latest release` checkbox is selected
- [ ] Ensure the `Create a discussion for this release ` checkbox is selected
- [ ] Upload the artifacts from the Jenkins build above and attach to the release
- [ ] Click `Publish release` button
- [ ] Announce on Discord 
- [ ] Publish latest docs to netapp.github.io
  - [ ] Make sure you're on the release branch `git switch release/$RELEASE`
  - [ ] The documentation version selector uses the short form of the release, so `23.02` NOT `23.02.0`
```bash
mike deploy --push --update-aliases $SHORT latest
```
- [ ] Merge release branch into main. The PR should use the `chore: ` prefix 
