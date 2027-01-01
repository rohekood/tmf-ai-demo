# Architecture: Test containers (Postgres, RabbitMQ)

Go integration tests run against real Postgres and RabbitMQ containers started with
testcontainers-go through the host's rootless Podman socket (`DOCKER_HOST`). Containers that are
not terminated stay on the shared host, and each one uses a slot of the per-user kernel key quota;
when it is used up no container can start at all. So every container must be terminated on every
exit path of the test.

## 1. Starting containers: `tmf/pkg/containertest`

Start containers only through `pkg/containertest` (test files only). It labels each container and
registers its cleanup; it also enforces this (section 4).

- **Whole package (TestMain).** `containertest.Run(m, setup)` runs `setup` to start containers,
  runs the tests, terminates everything the session tracked, and returns the exit code for
  `os.Exit`. Cleanup runs when setup fails, when tests fail and when they panic (the panic goes on
  after cleanup), so no exit path skips it:

  ```go
  func TestMain(m *testing.M) {
  	os.Exit(containertest.Run(m, func(ctx context.Context, s *containertest.Session) (err error) {
  		dbURL, err = s.Postgres(ctx, "app", "app", "secret")
  		return err
  	}))
  }
  ```

  `s.RabbitMQ(ctx)` returns the AMQP and management URLs. Extra testcontainers options (for
  example a stricter wait strategy) go after the arguments of `s.Postgres`. A fixture that must
  live exactly as long as the tests goes in a `containertest.RunnerFunc` around `m.Run()`.
- **One test.** `containertest.PostgresT(t, ...)` and `containertest.RabbitMQT(t)` start a
  container that is terminated when the test ends (`t.Cleanup`), whether it passed, failed or
  panicked. For any other container call `containertest.CleanupOn(t, c)` right after the start
  call, before checking its error (testcontainers may return a started container with an error).

Do not call `Terminate` yourself, and do not call `log.Fatal` or `os.Exit` in TestMain before the
cleanup ran: both skip deferred cleanup.

## 2. Labels and removing leftovers

Every container carries testcontainers' own labels (`org.testcontainers=true`,
`org.testcontainers.lang=go`, `org.testcontainers.sessionId=<id of the test process>`) and
`tmf.test-run=<run id>`. The run id is `TMF_TEST_RUN_ID` when set, otherwise random per test
process. To remove only your own leftovers, fix the id for the run:

```sh
export TMF_TEST_RUN_ID=$(uuidgen)
go test ./...
# afterwards, or after an interrupted run:
docker ps -aq --filter label=tmf.test-run=$TMF_TEST_RUN_ID | xargs -r docker rm -f
```

List what is there: `docker ps -a --filter label=org.testcontainers.lang=go --format '{{.ID}} {{.Image}} {{.Status}} {{.CreatedAt}}'`.
Remove all Go test containers of every run (shared host: only when nobody else's run is in
progress): `docker ps -aq --filter label=org.testcontainers.lang=go | xargs -r docker rm -f`.

## 3. Ryuk (the testcontainers reaper)

Ryuk is a sidecar container that removes a run's containers when the test process disappears, even
when it was killed. It is the safety net behind section 1, which cannot run when the process is
killed (SIGKILL, OOM, the `go test` timeout panics and exits without running cleanups of other
goroutines).

- The devcontainer used to set `TESTCONTAINERS_RYUK_DISABLED=true` (rootless Podman was believed
  unable to run the reaper). `.devcontainer/devcontainer.json` (workspace level) now sets it to
  `false` with `TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE` pointing at the host's socket path
  (`${localEnv:XDG_RUNTIME_DIR}/podman/podman.sock`); Ryuk ran unprivileged on rootless Podman when
  verified (2026-12-21). **An already running devcontainer keeps its old environment until it is
  rebuilt** ("Dev Containers: Rebuild Container"). Check: `echo $TESTCONTAINERS_RYUK_DISABLED`
  must print `false` (or nothing), and `docker ps --filter ancestor=testcontainers/ryuk:0.14.0`
  shows the reaper while a test run is in progress.
- With Ryuk disabled, the only protection is the cleanup in section 1 and section 2's command.
