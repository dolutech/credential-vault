# Security Policy

## Reporting a Vulnerability

Please **do not** open public issues for security vulnerabilities.

Report them privately through GitHub's private vulnerability reporting:

1. Go to the **Security** tab of this repository.
2. Click **Report a vulnerability**.
3. Describe the issue with as much detail as possible.

Direct link: <https://github.com/dolutech/credential-vault/security/advisories/new>

Please include:

- the affected version, tag, or commit;
- steps to reproduce, or a proof of concept;
- the impact you believe it has, if you have assessed it.

We aim to acknowledge reports within a few business days and to keep reporters
updated while a fix is prepared.

## Supported Versions

Security fixes are applied to the latest released version on `main`.

## Security Acknowledgments

We thank the following researchers for responsibly disclosing vulnerabilities:

- **Diego Rodrigues Pereira** ([github.com/diegoDrp-Dev](https://github.com/diegoDrp-Dev)) —
  for reporting the SSH host key verification weakness in the credential vault's
  `known_hosts` handling (missing `known_hosts` file and unrecognized key type
  entries could silently disable host key verification).
