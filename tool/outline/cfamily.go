package outline

import gts "github.com/odvcencio/gotreesitter"

const cDeclarations = `
(function_definition declarator: (_) @declarator) @function
(declaration declarator: (_) @declarator) @prototype
(type_definition declarator: (_) @declarator) @type
(struct_specifier name: (type_identifier) @name body: (_)) @struct
(union_specifier name: (type_identifier) @name body: (_)) @union
(enum_specifier name: (type_identifier) @name body: (_)) @enum
(field_declaration declarator: (_) @declarator) @field
(preproc_def name: (identifier) @name) @macro
(preproc_function_def name: (identifier) @name) @macro
`

const cppDeclarations = cDeclarations + `
(field_declaration declarator: (_) @declarator) @method
(class_specifier name: (_) @name body: (_)) @class
(namespace_definition name: (_) @name body: (_)) @namespace
(alias_declaration name: (type_identifier) @name) @type
`

// The type constructor nearest the name distinguishes a function from a variable that holds a function pointer.
func cDeclarator(node *gts.Node, lang *gts.Language) (name, parameters *gts.Node) {
	for node != nil {
		switch node.Type(lang) {
		case "identifier", "field_identifier", "type_identifier", "qualified_identifier",
			"operator_name", "destructor_name", "template_function", "template_method":
			return node, parameters
		case "function_declarator":
			parameters = node.ChildByFieldName("parameters", lang)
		case "pointer_declarator", "array_declarator", "reference_declarator":
			parameters = nil
		case "parenthesized_declarator", "attributed_declarator":
		default:
			return nil, nil
		}
		child := node.ChildByFieldName("declarator", lang)
		if child == nil {
			child = node.NamedChild(0)
		}
		node = child
	}
	return nil, nil
}
