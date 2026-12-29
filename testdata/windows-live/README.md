# Live Windows job fixture

Use a dedicated **private** test repository with trusted writers and no
unrelated workflows. The two files here are templates. The public Windows
preview workflow tests the registration adapter without registering a runner.

1. In a fresh branch named `feat/windows-hyperv-runner` in the private repository,
   copy only `windows-host.yml` into `.github/workflows/`. Replace
   `RUNSCALER_COMMIT` with the full reviewed commit SHA from `ysya/runscaler`.
2. Request a [repository runner registration token](https://docs.github.com/en/rest/actions/self-hosted-runners#create-a-registration-token-for-a-repository)
   for the private repository. Store only the short-lived token as the temporary
   Actions secret `RUNSCALER_WINDOWS_REGISTRATION`. Never put a PAT in this
   secret. Push just the host commit, then remove the temporary secret once
   GitHub has [queued the run](https://docs.github.com/en/actions/reference/security/secrets).
3. Wait for `Listener ready for two jobs` in the live host log. Push a second
   commit adding `.github/workflows/windows-jobs.yml` to the same branch.
   Its push event must point directly back to the host commit. There is a
   ten-minute window to finish both jobs after the host test starts.
4. Verify both workflows. The first job checks out the private repository,
   writes a marker outside the checkout and builds and runs a C# program.
   The next job requires a different runner and no leftover marker or binary.
   Both verify the Windows identity and check that host credentials are absent.

The host runs the Runscaler listener, controller and Hyper-V provider with a
capacity of one. The test supplies the registration token at the SDK's token
exchange, so PAT and GitHub App authentication are outside this test. It
requires two starts, two completions and zero leftover containers, then
deletes only the scale set it created. After an interrupted run, check for a
remaining test scale set named `runscaler-win-<host commit SHA>`, registrations
and queued jobs before retrying with a fresh commit pair.
