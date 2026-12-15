# core

The control plane every MediaVault product shares: accounts and sign-in,
devices and sessions, library grants, audit, and the admin API the web
app's `/admin` drives.

It is empty in the first import. Shared libraries (database, configuration
and secrets, problem responses, deny-by-default routing, TLS profile) and
then central authentication move here from `video/internal` and `audio/`
in the following changes.
