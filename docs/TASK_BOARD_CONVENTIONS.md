# Task board conventions

Rules the harness validator (`harness:validate-task-board`) does not encode itself. The board
format is in the harness block of `CLAUDE.md`.

## Closing a task as superseded or won't-do

The board has no `superseded` or `wontfix` status. `closed` means every checklist item is done and
no question is open, so an item that will never be implemented cannot stay `done: false` in a
closed task. Convention, which the validator already accepts (it checks shape, not wording):

1. Set the item's `done` to `true` and start its `step` with
   `[superseded by <task id or owner decision and date>, not implemented] `, followed by the
   original text. Never use the prefix for an item that was implemented.
2. Append a `decisions` entry on the task saying which items were superseded, by what, and why
   closing honestly is acceptable (nothing was delivered for them).
3. If the replacement work is another task, name it in the prefix and make sure that task exists
   on the board.
4. Move the file to `task/done/` in the same commit, as for any closed task.

Reviewers: an item with the `[superseded ...` prefix needs a matching decision; without one, send
the task back. Example: `task/done/gap-008-onetime-fee-payment.json`.

A first-class `superseded` marker in the validator would need a change in the harness plugin
(`rainoko/harness`); until then this convention applies.
