# Manual Testing: CAS to ARES Connection

This document outlines the steps to manually verify the connection between the CAS server and the ARES server.

ARES (remote execution of build steps) is experimental and not part of the documented setup.

## Prerequisites

- `abfs` CLI tool installed and in your PATH.
- `casfs` kernel module inserted

## 1. One-time Setup

Create a local ABFS instance configuration and point it to the local CAS server.

```bash
abfs instance create local
abfs --instance local --remote-servers localhost:50051 --tunnel-ports 0 --disable-tls config --write
```

## 2. Run CAS Server (Terminal 1)

Run an in-memory CAS server. This will be the server that ARES connects to.

```bash
abfs server --ares-enabled in-memory
```

> **Note:** You may see an error log initially because the ARES config does not exist yet.
> Example: `cannot read grpc.ARESServerConfig config`

## 3. Run ARES Server (Terminal 2)

Run the ARES server connected to the local instance.

```bash
abfs --instance local ares server
```

## 4. Create ARES Configuration (Terminal 3)

Create the expected configuration file in the CAS.

First, ensure cacheman is running for the instance:

```bash
export ABFS_INSTANCE=local
abfs cacheman restart
abfs cacheman ping
```

Then create the `server/ares` configuration.

**Interactive Method:**

1. Initialize the config reference (required for new servers):

```bash
abfs edit config:. -a
```

2. Create the ARES server config:

```bash
abfs edit config:server/ares -a
```

3. Enter this content:

```yaml
servers:
  - address: localhost:50052
    enabled: true
    cpu-count: 1
    memory-size: 1
    disk-size: 1
    cache-size: 1
```

**Non-Interactive Method:**

Use the `--stdin` flag to pipe the configuration content directly:

1. Initialize the config reference (required for new servers):

```bash
abfs edit config:. -a
```

2. Create the ARES server config by piping the YAML content:

```bash
cat <<YAML | abfs edit config:server/ares -a --stdin
servers:
  - address: localhost:50052
    enabled: true
    cpu-count: 1
    memory-size: 1
    disk-size: 1
    cache-size: 1
YAML
```

## 5. Verify Success

Check the **CAS Server (Terminal 1)** output. You should see a success message indicating the ARES server was added:

```text
Added ARES server "localhost:50052" to proxy
```