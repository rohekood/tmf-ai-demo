# Task board conventions

Rules the harness validator (`harness:validate-task-board`) does not encode itself. The board
format is in the harness block of `CLAUDE.md`.

## Work that will not be done in this task

The board has no `superseded` or `wontfix` status. `closed` means every checklist item is done and
no question is open. The rule that governs everything below: **never tick a checklist item whose
deliverable is not in the change.** An item that is superseded, abandoned or never implemented is
not done, and is never ticked, prefixed or reworded to look done.

### Never edit another task's checklist

A worker or reviewer never edits another task's checklist: not to add, reword, remove, move or
tick an item. When work belongs to another open task, create a follow-up task instead (naming the
other task by id in the description and, where useful, in `depends_on`). `decisions` are
append-only on every task: to correct one, append a new entry. The one exception is a follow-up
task created by the same PR, which that PR may keep editing. (Same rule as the `CLAUDE.md`
paragraph "Other tasks' checklists and decisions".)

### Handing an item off: MOVED

To hand an item to another task:

1. The item keeps its original text, prefixed `MOVED to <task-id>: <original text>`. Never delete
   an item, and never reword it smaller.
2. The receiving task (an existing open task, or a follow-up task created in the same PR) carries
   the item unticked, with its full original scope.
3. Append a `decisions` entry on the original task naming the receiving task and why.
4. Tick the MOVED item once the receiving task exists and holds the item; the original text
   stays verbatim after `MOVED to <id>: `, and the source task may then close. The receiving
   task carries the work. Owner decision of 2027-01-02
   (task `owner-board-moved-item-tick-policy`). The same applies to an item that can only be met
   by a later task.

### Work that is dropped rather than moved

If an item will never be implemented and no task takes it over, do not tick it. Keep the task
open and raise a `questions` entry or get the owner's decision; if the owner decides to drop it,
record that decision and hand the item off as MOVED to a task that states the drop. If the
validator blocks closing because an item is unticked, keep the task open or hand the item off as
MOVED. Never tick around the validator.

Reviewers: send a task back if an item is ticked without its deliverable in the change, if a
hand-off lacks the `MOVED to <task-id>:` text, the matching `decisions` entry or the unticked item
on the receiving task, or if a PR edits another task's checklist.

A first-class `superseded` marker in the validator would need a change in the harness plugin
(`rainoko/harness`); until then this convention applies.
