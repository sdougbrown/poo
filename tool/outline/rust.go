package outline

import gts "github.com/odvcencio/gotreesitter"

const rustDeclarations = `
(function_item name: (identifier) @name) @function
(function_signature_item name: (identifier) @name) @prototype
(impl_item type: (_) @name) @impl
(trait_item name: (type_identifier) @name) @trait
(struct_item name: (type_identifier) @name) @struct
(enum_item name: (type_identifier) @name) @enum
(union_item name: (type_identifier) @name) @union
(type_item name: (type_identifier) @name) @type
(mod_item name: (identifier) @name) @module
(foreign_mod_item (extern_modifier (string_literal) @name)) @extern
`

func rustDeclarationRange(node *gts.Node, lang *gts.Language) gts.Range {
	span := node.Range()
	for prev := node.PrevSibling(); prev != nil; prev = prev.PrevSibling() {
		if prev.Type(lang) == "attribute_item" {
			span.StartByte = prev.StartByte()
			span.StartPoint = prev.StartPoint()
		} else if !prev.IsExtra() {
			break
		}
	}
	return span
}
