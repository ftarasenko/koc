# Moving a deployment's secrets to a newer release

`koc vault kv export` and `koc vault kv import` carry a deployment's Vault KV v2
secrets from one release to the next, for example from a ks2025.1 cloud into a
ks2026.2.x one. The Vault layout (`<engine>/<prefix>/<env>/<secret>`) is the same
across these releases, so the secrets are restored under the same paths unless
you remap them.

This covers the Vault part only. The other state of a deployment (the Ironic
database, the CMDB, identity data) has its own native backup and is not touched
by `koc`.

## Steps

1. Create a key pair once, on the operator's machine (keep the private key off CI):

   ```sh
   openssl genrsa -out koc-export.key 4096
   openssl rsa -in koc-export.key -pubout -out koc-export.pub
   ```

2. On the old release, export the deployment's subtree with the public key. The
   report is encrypted, so it can travel as a CI artifact:

   ```sh
   koc vault kv export deployments/<env> --recipient koc-export.pub -o vault.xml
   ```

   An old pipeline that only has `vault-helper.py --junit-save` produces a
   cleartext report of the same shape; `import` reads it with `--allow-plaintext`.
   Treat that file as a secret and delete it after the import.

3. On the new release, look at the plan, then import:

   ```sh
   koc vault kv import vault.xml -i koc-export.key --dry-run
   koc vault kv import vault.xml -i koc-export.key
   ```

   Add `--src-prefix`/`--dst-prefix` when the environment has a new name, and
   `--skip-existing` when the new Vault already holds secrets you want to keep.

4. Check the result with `koc vault kv list` and `koc vault kv get`. The summary
   line on stderr counts the secrets written, skipped and unreadable at the source.

## What does not carry over

- Older KV versions and `custom_metadata`: only the latest version is exported.
- A secret the export could not read (a failed test case), and an empty secret.
  The import refuses a report with unreadable secrets unless `--allow-unreadable`,
  so an incomplete restore is a choice, not a surprise.
- In an `ssl_certificates` secret, a value that is not a string.
- Secrets that the new release does not use are restored too; remove them in Vault
  if they should not exist.
