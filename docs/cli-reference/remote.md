---
title: "bd remote"
description: "Manage personal HTTP and BDP services"
---

{/* AUTO-GENERATED: do not edit manually */}

Generated from `bd help --doc remote`.

Manage personal HTTP and BDP services

```
bd remote [command]
```

## bd remote add

Register a personal service without contacting it

```
bd remote add NAME URL [flags]
```

**Flags:**

```
      --protocol string   Select auto (default, v0 first), bdp or v0 on first use
```

## bd remote default

Inspect, select or clear the user fallback

```
bd remote default [NAME] [flags]
```

**Flags:**

```
      --clear   Clear the selected default
```

## bd remote list

List personal services

```
bd remote list [flags]
```

## bd remote login

Verify and save a login for a remote service

```
bd remote login [NAME... | URL] [flags]
```

**Flags:**

```
      --all                 Select all registered remotes instead of the current destination
      --browser             Reserved, configure browser login in the helper
      --device              Reserved, configure device login in the helper
      --provider string     Authentication provider (see bd remote providers) (default "bearer")
      --token-env string    Read a BD_TOKEN_ variable on every request
      --token-file string   Read a private token file and save it in the OS keychain (or, without one, bd's private file store)
      --with-token          Read a token from stdin and save it in the OS keychain (or, without one, bd's private file store)
```

## bd remote logout

Forget saved logins without removing remote registrations

```
bd remote logout [NAME... | URL] [flags]
```

**Flags:**

```
      --all      Select all registered remotes instead of the current destination
      --revoke   Request issuer revocation as well as local logout (unsupported by bearer)
```

## bd remote providers

List available authentication providers

```
bd remote providers [NAME] [flags]
```

## bd remote remove

Forget a personal service

```
bd remote remove NAME [flags]
```

**Flags:**

```
      --force   Clear all user and directory defaults naming this remote
```

## bd remote show

Inspect a personal service

```
bd remote show NAME [flags]
```

## bd remote status

Inspect a login or verify protected access

```
bd remote status [NAME] [flags]
```

**Flags:**

```
      --check   Verify protected access without prompting
```

## bd remote whoami

Inspect saved logins (opaque bearer identity is unknown)

```
bd remote whoami [NAME... | URL] [flags]
```

**Flags:**

```
      --all   Select all registered remotes instead of the current destination
```
