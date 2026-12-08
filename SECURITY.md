# Security policy

Rida stores database credentials and connects to production databases, so we
treat security reports as a priority.

## Reporting a vulnerability

Please do not open a public issue, pull request or discussion for a security
problem.

Report it privately through GitHub: open the repository's **Security** tab and
choose **Report a vulnerability**. Only the maintainers can see the report.

Include what you can of:

- the version or commit you tested;
- the operating system;
- steps to reproduce, and what an attacker gains;
- any proof-of-concept code.

We aim to acknowledge a report within three working days and to agree a
disclosure date with you once a fix is ready. We will credit you in the release
notes unless you ask us not to.

## Supported versions

Rida has not had a release yet. Until 1.0, only the latest commit on `main`
receives fixes.

## Scope

In scope:

- leaks of passwords or API keys, for example to logs, files outside the OS
  keychain, or the web view;
- statements that run against a database without the user's approval;
- data sent anywhere other than the user's databases and their configured
  model endpoint;
- code execution through a malicious database server, result set or file the
  app opens.

Out of scope: vulnerabilities in a database server itself, and attacks that
need an already compromised user account on the same machine.
