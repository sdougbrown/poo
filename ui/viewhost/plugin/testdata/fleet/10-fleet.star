# A fleet footer: one row per other session on the connection, naming the
# repository it works in and the branch it is on. A render of a session alone
# has no rows, so the slot is the session's own base.
plugin("fleet", {})

slot("footer.left", lambda state, ui: [
    line([seg(ui.cwd.base, "muted")]),
    ] + [
    line([seg("%s %s %s" % (id, row.focus.base if row.focus else row.dir_base, row.branch), "muted")])
    for id, row in sorted(ui.siblings.items())
    ])
