# Deployment packages

## Purpose
Local rendering of the single-instance Kubernetes drive profile. The NAS drive runs from root Compose. Euro-Office and its Kubernetes deployment are removed (whole-drive E2E D10).

## Ownership
Owns `render.py` and the generated installation contract. Root Compose owns NAS mounts and runtime environment.

## Local Contracts
- Rendering performs no cluster writes, remote connections or readiness claims.
- Generated `INSTALL.txt` names only origins the operator supplied; no deployment's hosts are built in.
- Drive images are digest-pinned for production manifests; workloads target amd64.
- Credentials come from a precreated `drive-integrations` Secret; the output directory is mode 0700. Generated manifests are never committed.
- TLS, ingress class, storage class and independent bulk storage are operator inputs. A PVC alone does not establish an independent backup destination.
- A NAS connection is an external endpoint; kubeconfig grants no NAS authority.

- The non-root drive container sets `allowPrivilegeEscalation: false`, drops all capabilities, uses the `RuntimeDefault` seccomp profile and a read-only root filesystem with an emptyDir at `/tmp`.

## Work Guidance

## Verification
- `python -m unittest discover -s deploy -p '*_test.py'`

## Child DOX Index
- `vault-gateway/` owns the isolated CryptPad staging transport and Compose project.
- `vault-browser/` owns the independent browser staging site and its acceptance.
