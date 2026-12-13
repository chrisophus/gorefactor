# Context envelope: how a change is expanded

`internal/changectx` reads a diff and returns an envelope of expansions, each with a role
(enclosing, caller, test, callee, type, sibling, history, removal). The caller and test roles come
from one walk: every identifier the type checker resolves to a changed declaration.

## A struct that only gains or edits fields

A reference to a type shows the change reaches that code only when the change alters what the
reference means. Adding a field does not, so a fields-only struct change is followed by field, not
by type.

A changed struct type is **fields-only** when every changed line of its declaration sits on a
named field (its doc comment and tag included). For such a type:

- the type's name is not a target of the uses walk; each changed field is, so a use site is a
  selector or a composite-literal key that names that field;
- a field the change adds has no uses outside the diff, so it yields no caller or test expansion;
- `details.calls` (caller) and `details.covers` (test) name the field as `pkg.Type.Field`.

Any other change to the type keeps the type as the target: a changed line on the `type` line or
the closing brace, an embedded field (it changes the method set), a removed line, a type that is
not a struct. The enclosing, type, sibling and history roles are the same in every case.
