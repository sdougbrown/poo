# The naming plugin: an intent names the session, a render shows the count,
# and a slash command's before-handler names it before the registered
# command runs.
plugin(name = "naming", state = {"named": 0})

def name_it(self, ui, args):
    rename(args["name"])
    self.named = self.named + 1

intent("name", name_it, title = "Name the session", args = {"name": "string"})

def set_title(self, ui, name):
    rename(name + " (title)")
    self.named = self.named + 1

slash("/title", "avenor_peers", arg = "name", fixed = {"action": "rename"}, before = set_title)

def explode(self, ui, name):
    fail("the before-handler failed")

slash("/boom", "avenor_peers", arg = "name", fixed = {"action": "rename"}, before = explode)

def left(self, ui):
    return [line([seg(" named " + str(self.named) + " ")])]

slot("footer.left", left)
