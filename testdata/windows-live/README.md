# Live Windows job fixture

Use a dedicated **private** test repository with trusted writers and no
unrelated workflows. The workflows here are templates. The public Windows
preview workflow tests the registration adapter without registering a runner.

Choose one job template per host. Keep `RUNSCALER_WINDOWS_E2E` set to `'1'`
for the sequential test or change it to `'parallel'` in `windows-host.yml`
for the parallel test.

- `windows-jobs.yml` runs a build and then checks that a fresh runner has
  neither the previous marker nor the compiled binary. Capacity is one.
- `windows-parallel.yml` runs two independent MSBuild jobs with one CPU and
  2 GiB per runner. Both programs check their own marker at the same absolute
  path for 60 seconds. The host requires two busy runners for at least ten
  seconds and inspects both live Hyper-V containers during the overlap.

1. On the `feat/windows-hyperv-runner` branch in the private repository,
   copy only `windows-host.yml` into `.github/workflows/`. Replace
   `RUNSCALER_COMMIT` with the full reviewed commit SHA from `ysya/runscaler`.
2. Request a [repository runner registration token](https://docs.github.com/en/rest/actions/self-hosted-runners#create-a-registration-token-for-a-repository)
   for the private repository. Store only the short-lived token as the temporary
   Actions secret `RUNSCALER_WINDOWS_REGISTRATION`. Never put a PAT in this
   secret. Push just the host commit, then remove the temporary secret once
   GitHub has [queued the run](https://docs.github.com/en/actions/reference/security/secrets).
3. Wait for `Listener ready for two jobs` in the live host log. Push a second
   commit adding the chosen job template to `.github/workflows/` on the same branch.
   Its push event must point directly back to the host commit. There is a
   ten-minute window to finish both jobs after the host test starts.
4. Require both workflows to pass. Check the two distinct runner IDs. In
   parallel mode, compare the start and finish times of the two marker steps
   in GitHub Actions to verify the programs actually overlapped.

The host runs the Runscaler listener, controller and Hyper-V provider.
The test supplies the registration token at the SDK's token
exchange, so PAT and GitHub App authentication are outside this test. It
requires two starts, two completions and zero leftover containers, then
deletes only the scale set it created. After an interrupted run, check for a
remaining test scale set named `runscaler-win-<host commit SHA>`, registrations
and queued jobs before retrying with a fresh commit pair.
