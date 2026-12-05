# What the Leash operator needs in Vault (see docs/vault.md).
path "sys/policies/acl/leash.*"      { capabilities = ["create", "read", "update", "delete"] }
path "auth/kubernetes/role/leash.*"  { capabilities = ["create", "read", "update", "delete"] }
path "auth/jwt/role/leash.*"         { capabilities = ["create", "read", "update", "delete"] }
# Revoking the tokens of exited pods (vault.authMethod jwt).
path "auth/token/accessors"          { capabilities = ["list", "sudo"] }
path "auth/token/lookup-accessor"    { capabilities = ["update"] }
path "auth/token/revoke-accessor"    { capabilities = ["update"] }
path "sys/auth"                      { capabilities = ["read", "sudo"] }
path "identity/lookup/entity"        { capabilities = ["update"] }
path "identity/entity"               { capabilities = ["create", "update"] }
path "identity/entity/name/leash.*"  { capabilities = ["read"] }
path "identity/entity/id/*"          { capabilities = ["read", "update", "delete"] }
path "identity/entity-alias"         { capabilities = ["create", "update"] }
