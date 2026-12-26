package config

import (
	_ "embed"
	"fmt"
	"os"

	"github.com/sdougbrown/poo/provider/auth"
	"github.com/sdougbrown/poo/provider/catalog"
)

// builtin-models.yaml is the built-in providers' record: the models the
// upstream endpoints do not list, declared in poo's own models-file
// vocabulary. It is read through the same path poo's own models file takes,
// so one vocabulary and one decode serve both.
//
//go:embed builtin-models.yaml
var builtinModelsData []byte

// builtinModelsName is what the record's errors name when the data is the
// one this package carries.
const builtinModelsName = "builtin-models.yaml"

// applyBuiltinProviders adds the layer the built-in providers declare.
//
// The providers are offered when a credential file is there, because they
// are what its credential can run. A settings file that names no credential
// file, and has none at the default path, gains no models it did not ask
// for. They are the layer's fallback: the models file is the operator's word
// and overrules them by name.
//
// Built-in endpoints are not gated here: once every layer is read,
// gateBuiltinEndpoints holds each built-in endpoint and its built-in models
// to the credential the merged endpoint resolves to, after settings and
// models-file overrides apply. A credential file holding another provider's
// credential does not wake an endpoint whose resolved key is absent.
//
// A replacement the environment names is read wherever it is named, gate or
// not: an explicit name is a promise, and a file that does not read fails
// the load.
func (s *Settings) applyBuiltinProviders(override string) error {
	offered := s.credentialPath != "" && fileExists(s.credentialPath)
	if override == "" && !offered {
		return nil
	}
	layer, err := builtinLayer(override)
	if err != nil {
		return &Error{Code: CodeInvalid, Message: "the built-in providers do not read", Err: err}
	}
	if offered {
		s.recordBuiltin(layer)
		s.addLayer(layer)
	}
	return nil
}

// recordBuiltin remembers what the built-in layer contributed so the gate can
// drop the built-in endpoints and models once every layer has been read.
func (s *Settings) recordBuiltin(layer catalog.FileSettings) {
	if s.builtinEndpoints == nil {
		s.builtinEndpoints = map[string]bool{}
	}
	if s.builtinModels == nil {
		s.builtinModels = map[string]bool{}
	}
	for name := range layer.Endpoints {
		s.builtinEndpoints[name] = true
	}
	for name := range layer.Models {
		s.builtinModels[name] = true
	}
}

// overrideBuiltin forgets the built-in endpoints and models a models file
// replaces by name: the file's declaration is the operator's word and rides no
// gate. A built-in model under an endpoint the file re-declares is still a
// built-in model, so the endpoint name alone is forgotten, not its models.
func (s *Settings) overrideBuiltin(layer catalog.FileSettings) {
	for name := range layer.Endpoints {
		delete(s.builtinEndpoints, name)
	}
	for name := range layer.Models {
		delete(s.builtinModels, name)
	}
}

// gateBuiltinEndpoints drops the built-in layer's endpoints and models whose
// credential is not in reach of the merged endpoint.
//
// An endpoint takes the key through the same rungs the key's own resolution
// reads, in the same order: the environment variable the merged endpoint
// names, the credential file's entry for the provider that reads it, and the
// literal the settings carry for an endpoint of the same name. A read of the
// file that fails is a file that holds nothing: the variable and the literal
// are the other ways in. An endpoint that reads no key is served as it
// stands; the one keyless endpoint that is not, the Codex one, is held to the
// oauth credential the file holds under its own name.
//
// The gate runs once every layer is read, so a settings or models-file entry
// that re-declares a built-in endpoint gates the built-in models by the
// credential the session actually resolves.
func (s *Settings) gateBuiltinEndpoints() {
	dropped := map[string]bool{}
	for name := range s.builtinEndpoints {
		if s.missingMergedCredential(name) {
			dropped[name] = true
			delete(s.modelsFileLayer.Endpoints, name)
		}
	}
	for name := range s.builtinModels {
		entry, ok := s.modelsFileLayer.Models[name]
		if !ok {
			continue
		}
		if dropped[entry.Endpoint] || s.missingMergedCredential(entry.Endpoint) {
			delete(s.modelsFileLayer.Models, name)
		}
	}
	s.builtinEndpoints = nil
	s.builtinModels = nil
}

// missingMergedCredential reports whether the endpoint a name resolves to
// needs a key and none is in reach.
func (s *Settings) missingMergedCredential(name string) bool {
	endpoint, ok := s.mergedEndpoint(name)
	if !ok {
		return true
	}
	if endpoint.Credential.Source == catalog.CredentialNone {
		if name != auth.ProviderCodex {
			return false
		}
		held, err := (auth.Credentials{Path: s.CredentialFile()}).Holds(name)
		return !(err == nil && held)
	}
	return !s.EndpointKeyPresent(name, endpoint.Credential)
}

// mergedEndpoint returns the endpoint the catalog builds for a name from the
// models file layer and the settings layer.
func (s *Settings) mergedEndpoint(name string) (catalog.Endpoint, bool) {
	var file *catalog.EndpointSettings
	if endpoint, ok := s.modelsFileLayer.Endpoints[name]; ok {
		file = &endpoint
	}
	var settings *catalog.EndpointSettings
	if endpoint, ok := s.Endpoints[name]; ok {
		converted := endpoint.catalogEndpoint()
		settings = &converted
	}
	return catalog.EffectiveEndpoint(name, file, settings)
}

// endpointKey resolves the key an endpoint reads: the environment variable
// the endpoint names, then the credential poo's file holds for the provider
// that reads the same variable, then the literal the settings carry for an
// endpoint of the same name. The catalog holds no secret, so the literal is
// read where it is written.
//
// The order is the operator's intent, most explicit first: a variable set in
// the environment is the answer the process was told to use, and a stored
// credential must not override it silently. The operator's own sign-in
// outranks a literal that was written before it.
func (s *Settings) EndpointKey(name string, credential catalog.Credential) string {
	if credential.Source == catalog.CredentialEnv {
		if key := os.Getenv(credential.Env); key != "" {
			return key
		}
		// The environment variable's name is the one fact an endpoint's declaration and a
		// provider's declaration both carry, so it is the join: an endpoint that reads the
		// variable a provider stores its key under is served by that provider's credential,
		// and no endpoint name is hardcoded here.
		for _, provider := range auth.KeyProviders() {
			if !ReadsProviderKey(credential, provider) {
				continue
			}
			// An absent or unreadable credential is not a failure here: the next rung answers.
			stored, err := (auth.Credentials{Path: s.CredentialFile()}).Read(provider)
			if err == nil && stored.Key != "" {
				return stored.Key
			}
		}
	}
	if named, ok := s.Endpoints[name]; ok {
		return named.APIKey
	}
	return ""
}

// ReadsProviderKey reports whether an endpoint's credential reads the key a provider
// stores.
//
// The environment variable's name is the join, and it is the one rule two callers ask:
// the key's own resolution, and a caller that reports what a provider's sign-in serves. A
// second copy of the rule would answer one of them after the rule changed and not the
// other.
func ReadsProviderKey(credential catalog.Credential, provider auth.Provider) bool {
	if credential.Source != catalog.CredentialEnv {
		return false
	}
	return provider.Env != "" && credential.Env == provider.Env
}

// EndpointKeyPresent reports whether the key an endpoint reads is in reach,
// and an endpoint that reads none is served as it stands. It is the presence
// answer to endpointKey's resolution: a caller that filters models by what an
// operator can run asks what a session would find, and finds it without
// holding any secret.
func (s *Settings) EndpointKeyPresent(name string, credential catalog.Credential) bool {
	if credential.Source == catalog.CredentialNone {
		return true
	}
	return s.EndpointKey(name, credential) != ""
}

// builtinLayer reads the built-in providers' record — or the file an
// override names — and returns the layer it declares.
func builtinLayer(override string) (catalog.FileSettings, error) {
	source := builtinModelsName
	data := builtinModelsData
	if override != "" {
		source = override
		var err error
		data, err = os.ReadFile(override)
		if err != nil {
			return catalog.FileSettings{}, fmt.Errorf("reading %s: %w", override, err)
		}
	}
	document, err := normalize(stripDocumentBOM(data), FormatYAML, "the built-in providers")
	if err != nil {
		return catalog.FileSettings{}, fmt.Errorf("%s: %w", source, err)
	}
	layer, err := modelsLayer(source, document)
	if err != nil {
		return catalog.FileSettings{}, fmt.Errorf("%s: %w", source, err)
	}
	return layer, nil
}
