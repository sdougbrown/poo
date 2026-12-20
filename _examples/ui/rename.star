# rename: a /rename slash command that names the poo session and the
# Avenor peer label.
#
# Install it by copying this file into poo's ui directory
# (~/.config/poo/ui/ on Linux), with Avenor's generated registry manifest
# registered in cli_registry.paths. The typed name is the only thing the
# person supplies; the registered command and its fixed arguments come from
# this declaration.
#
# The before-handler runs first, on the session's own view: rename() records
# the name in the session log, so the listing, the wire and attached clients
# see it. publish("name", name) mirrors the name as rename.name, for
# footer plugins to draw. Then the registered command renames the Avenor peer.

plugin(name = "rename")

def set_name(self, ui, name):
    rename(name)
    publish("name", name)

slash("/rename", "avenor_peers", arg = "name", fixed = {"action": "rename"},
      before = set_name, help = "Rename this session for poo and Avenor peers")
