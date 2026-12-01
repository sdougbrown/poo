package outline

const javascriptDeclarations = `
(function_declaration name: (identifier) @name) @function
(generator_function_declaration name: (identifier) @name) @function
(variable_declarator name: (identifier) @name
  value: [(arrow_function) (function_expression)]) @function
(class_declaration name: (identifier) @name) @class
(method_definition name: (property_identifier) @name) @method
`
