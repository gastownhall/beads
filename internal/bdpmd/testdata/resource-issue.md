# Import drops the last row

`bd-42` · issue/bug · rev `r7`

- **status:** open
- **priority:** 1
- **labels:** import, data-loss
- **notes:** Seen twice this week.
- **estimate:**
  - **points:** 3
  - **confidence:** low

## description

### What happens

The last row of a CSV is dropped when the file has no trailing newline.

#### Steps

1. Make a file with two rows and no trailing newline.
2. Run the import.

```sh
# this line is code, not a heading
printf 'a,b\n1,2' > two.csv
```
