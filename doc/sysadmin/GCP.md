# ABFS / Google Cloud CAS server

Use `abfs server gcp` instead of `abfs server file-based` if you want multiple CAS servers to share the same storage. For a single server with local storage, follow the [file-based setup](README.md#file-based-server) instead.

This server implementation stores Git projects and refs in Spanner, objects and build cache mappings in Bigtable, and large chunks of file content in Cloud Storage.

There is no existing functionality to migrate from one implementation to another.

[Install ABFS](../../README.md#install-abfs) on the server and [choose a transport mode](README.md#choose-a-transport-mode). You don't need CASFS on the server.

## Create the storage

These one-time steps are for a **new** server. ABFS doesn't create the resources for you. You'll need a billing-enabled Google Cloud project, the [Google Cloud CLI](https://cloud.google.com/sdk/docs/install), and permission to create the resources. Spanner and Bigtable instances cost money even when ABFS is idle.

1. Enable the Spanner, Bigtable, Bigtable Admin and Cloud Storage APIs in your project. Create a [Spanner instance](https://cloud.google.com/spanner/docs/create-manage-instances) and a [Bigtable instance](https://cloud.google.com/bigtable/docs/creating-instance) in the same project. Choose locations close to your CAS server. For a first deployment, use one Bigtable cluster.

2. From the root of the ABFS checkout, fill in the empty variables. Use the instance IDs, not the display names. Pick a globally unique bucket name without `gs://`.

    ```sh
    PROJECT=
    SPANNER_INSTANCE=
    BIGTABLE_INSTANCE=
    BUCKET=
    REGION=
    DB=cas
    ```

3. Create a GoogleSQL database with [spanner.sql](spanner.sql), the three Bigtable tables and a private bucket. Keep the table and column family names exactly as shown.

    ```sh
    gcloud spanner databases create "$DB" --project="$PROJECT" \
      --instance="$SPANNER_INSTANCE" --ddl-file=doc/sysadmin/spanner.sql

    gcloud bigtable instances tables create objects --project="$PROJECT" \
      --instance="$BIGTABLE_INSTANCE" --column-families="meta:maxversions=1,data:maxversions=1"
    gcloud bigtable instances tables create chunks --project="$PROJECT" \
      --instance="$BIGTABLE_INSTANCE" --column-families="data:maxversions=1"
    gcloud bigtable instances tables create maps --project="$PROJECT" \
      --instance="$BIGTABLE_INSTANCE" --column-families="cf:maxversions=1"

    gcloud storage buckets create "gs://$BUCKET" --project="$PROJECT" \
      --location="$REGION" --uniform-bucket-level-access --public-access-prevention
    ```

    Don't configure the bucket or tables to delete data based on age. Old objects can still be part of an active workspace or a cached build.

## Give the server access

The server uses [Application Default Credentials](https://cloud.google.com/docs/authentication/application-default-credentials). On Compute Engine, attach a service account to the server VM with the `cloud-platform` access scope. Grant the service account these roles on the resources you created:

| Resource | Role |
| --- | --- |
| Spanner database | Cloud Spanner Database User (`roles/spanner.databaseUser`) |
| Bigtable instance | Bigtable User (`roles/bigtable.user`) |
| Cloud Storage bucket | Storage Object Admin (`roles/storage.objectAdmin`) |

Clients and git-pushers don't need those roles. They connect to the CAS server as usual. For large downloads the server can also return short-lived signed URLs, so clients may need network access to Cloud Storage.

## Start the server

On the CAS server machine, set `PROJECT`, `SPANNER_INSTANCE`, `BIGTABLE_INSTANCE`, `BUCKET` and `DB` to the same values as above. `--instance` after `gcp` is the **Spanner** instance, not the Bigtable instance or a client instance. The defaults for `--db` and `--bt-instance` are `cas` and `objects`, respectively.

The examples use the default Bigtable app profile. To use a different one, add `--bt-app-profile <profile-id>` after `gcp`.

> [!WARNING]
> Cloud IAM controls how the server accesses storage, not who can use ABFS. These examples don't enable client authentication or ACLs. Restrict port 50051 (gRPC) to trusted clients and git-pushers and port 9090 (HTTP) to trusted administrators before you start the server. The HTTP port has no authentication or TLS.

<details>
<summary>With TLS</summary>

Set both certificate paths. Check that the server prints `TLS enabled.`

```sh
TLS_CERT_FILE=
TLS_KEY_FILE=
abfs server --port 50051 --http-port 9090 --log-sample-rate .01 \
  --tls-cert-file "${TLS_CERT_FILE:?Set TLS_CERT_FILE}" \
  --tls-key-file "${TLS_KEY_FILE:?Set TLS_KEY_FILE}" \
  gcp --project "$PROJECT" --instance "$SPANNER_INSTANCE" --db "$DB" \
  --bt-instance "$BIGTABLE_INSTANCE" --bucket "$BUCKET"
```

</details>

<details>
<summary>Without TLS</summary>

Use this only on an isolated network.

```sh
abfs server --port 50051 --http-port 9090 --log-sample-rate .01 \
  gcp --project "$PROJECT" --instance "$SPANNER_INSTANCE" --db "$DB" \
  --bt-instance "$BIGTABLE_INSTANCE" --bucket "$BUCKET"
```

</details>

## Run multiple servers (optional)

The CAS servers are stateless. To add capacity or keep serving requests while you replace a VM:

1. Run the same command on each VM, pointing every server at the **same** Spanner database, Bigtable instance and bucket. You only create the storage once.
2. Put the servers behind a load balancer that supports gRPC. Route client traffic to port 50051, not the HTTP diagnostics port. If you use TLS, the certificate that clients see must cover the load balancer's hostname.
3. Use the load balancer's address for both clients and git-pushers. Adding CAS servers increases serving capacity, not the capacity of Spanner or Bigtable. Monitor those services separately.

## Configure clients and git-pushers

Continue with [Configuration](README.md#configuration) in the main guide. Set `SERVER` to the load balancer's hostname or, for a single server, the CAS server's hostname. You only need to create the shared configuration once.

Reading back the git-pusher configuration checks that the server can resolve a ref in Spanner and retrieve the configuration from Bigtable. It doesn't test the Cloud Storage bucket, which the server uses for larger objects.
