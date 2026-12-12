# Write rows

`imp-write` · issue/task · rev `39cad219`

- **status:** open
- **priority:** 2

## outbound

- **total:** 4

### items

1. - **type:** rel/dependency/blocks
   - **id:** `edges/imp-write.blocks.imp-parse@adb6ed1b`
   - **far:** `imp-parse`
   - **rep:**
     - **id:** `imp-parse@94c7bc3d`
     - **type:** issue/task
     - **body:**
       - **title:** Parse the file
       - **status:** closed
       - **priority:** 1
2. - **type:** rel/dependency/blocks
   - **id:** `edges/imp-write.blocks.imp-schema@b277529f`
   - **far:** `imp-schema`

## inbound

- **total:** 2

### items

| type                           | id                                                    | far          |
| ------------------------------ | ----------------------------------------------------- | ------------ |
| rel/dependency/blocks          | `edges/imp-docs.blocks.imp-write@86e77b10`            | `imp-docs`   |
| rel/dependency/discovered-from | `edges/imp-schema.discovered-from.imp-write@cbc81267` | `imp-schema` |
