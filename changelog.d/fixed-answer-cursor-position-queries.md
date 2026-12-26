---
headline: Programs that ask where the cursor is get an answer
---
- **A program that asks the terminal where the cursor is now gets an answer.**
  Nothing in Quil answered it, so the program waited out its own timeout and
  failed: atuin's inline search in a pane taller than its `inline_height`
  stopped with "The cursor position could not be read within a normal
  duration", and other programs that draw themselves below the prompt behaved
  the same way.

  The daemon now answers the cursor position report and the status report
  (DSR 6 and 5) once for each pane, from the program's own output only.
  Queries about the terminal's features (DA1 and others) still go unanswered.
