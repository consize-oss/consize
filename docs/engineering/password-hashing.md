# Password hashing

Consize stores passwords as Argon2id hashes, each with its own 16-byte random
salt and the settings used to make it. The code is in `internal/password`.

| Setting | Value |
|---|---|
| Memory | 19 MiB |
| Passes | 2 |
| Threads | 1 |
| Hashes at once | 4, so at most 76 MiB |
| Wait for a turn | 5 seconds, then `503 unavailable` |

This is an [OWASP-recommended](https://cheatsheetseries.owasp.org/cheatsheets/Password_Storage_Cheat_Sheet.html)
setting for Argon2id. A stored hash that asks for more than 256 MiB or 16 passes
is refused, so a damaged row cannot exhaust memory.

## Measurements

One hash on an Apple M1, Go 1.27, 2027-01-01:

| Memory | Passes | Time |
|---|---|---|
| 19 MiB | 2 | 34 ms |
| 46 MiB | 1 | 42 ms |
| 64 MiB | 3 | 145 ms |

With four at once, 64 MiB would need 256 MiB, which is too much for a small
container. Measure again with:

```sh
go test -run xxx -bench . ./internal/password/
```

## Raising the settings

Change `password.Default`. Each person's hash is replaced at their next
successful sign-in; until then the old one keeps working. During that time an
account with an old hash takes a different time to check than an unknown account,
so response times can show that it exists.

## Common passwords

`internal/password/common.txt` holds 15,848 truncated hashes of common and
breached passwords of 15 characters or more, taken from two
[SecLists](https://github.com/danielmiessler/SecLists) files (MIT licence). It is
checked locally and ignores case. To rebuild it from the pinned sources:

```sh
go generate ./internal/password
```
