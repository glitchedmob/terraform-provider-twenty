# Terraform provider for Twenty

Manage Twenty roles and workspace memberships with Terraform. Requires **Twenty v2.75.2 or later**.

The provider is not yet published to the Terraform Registry. See [setup and authentication](docs/guides/authentication.md) to use a local build.

## Documentation

- [Provider configuration](docs/index.md)
- Roles: [manage custom roles](docs/resources/role.md) or [look up existing roles](docs/data-sources/role.md)
- [Manage workspace memberships](docs/resources/workspace_member.md)
- [Read the current workspace](docs/data-sources/workspace.md)
- [Bulk membership and recovery](docs/guides/membership.md)

The provider uses Twenty's Metadata API. It does not manage workspaces, global users/passwords, object/field permissions, or CRM records.

## Development

Use the Go version in `go.mod`, Terraform 1.14.7 and OpenTofu 1.13.9, as in CI. Tools run through `go tool`; no global installs are needed.

```shell
go mod download
make generate fmt-check lint test build generate-docs validate-docs
```

These checks need no Twenty credentials or running instance. `make testacc` requires Docker Compose and creates a disposable stack. Never run acceptance tests against a live deployment or commit credentials, Terraform state, or private member data.

Set `TF_ACC_TERRAFORM_PATH` and `TF_ACC_TOFU_PATH` to the absolute paths of the pinned executables, not version-manager shims. Setting `TF_ACC_TOFU_PATH` enables the native OpenTofu lifecycle test. CI runs both CLIs. On macOS, use `TMPDIR=/tmp` to keep plugin socket paths short.

`docs/` is generated. Edit `templates/`, `examples/`, or schema descriptions in `internal/provider/`, then run `make generate-docs validate-docs`. See [GraphQL generation](graphql/README.md) for schema provenance and client updates.

## License

[MPL-2.0](LICENSE). The bundled Twenty Metadata schema is [MIT-licensed](graphql/LICENSE).
