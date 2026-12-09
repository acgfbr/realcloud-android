# Security policy

`realagent` controls phones over USB debugging, so we take security reports seriously.

## Reporting a vulnerability

Please **do not open a public issue**. Report privately in one of these ways:

- GitHub: **Security → Report a vulnerability** on this repository (private advisory), or
- e-mail: **a@real.cloud** with "security" in the subject.

Include what you found, how to reproduce it, the affected version (`realagent version`) and the impact you expect.

## What to expect

- We acknowledge the report within **3 business days**.
- We keep you updated while we investigate and fix it.
- We coordinate the disclosure with you and credit you if you want. We aim to publish a fix within **90 days**.

## Supported versions

Only the latest release receives security fixes.

## Scope

In scope: the agent in this repository (`agent/`, `android/`), including the local MCP server and anything that lets a website, another machine or an app on the phone control the device or read data it should not.
