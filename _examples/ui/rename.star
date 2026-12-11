# rename: a /rename slash command over Avenor's avenor_peers tool.
#
# Install it by copying this file into poo's ui directory
# (~/.config/poo/ui/ on Linux), with Avenor's generated registry manifest
# registered in cli_registry.paths. The typed name is the only thing the
# person supplies; the registered command and its fixed arguments come from
# this declaration.

plugin(name = "rename")
slash("/rename", "avenor_peers", arg = "name", fixed = {"action": "rename"},
      help = "Rename this session for Avenor peers")
