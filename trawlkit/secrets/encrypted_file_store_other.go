//go:build !darwin

package secrets

func platformPluginSecretStore(stateRoot string) (PluginSecretStore, error) {
	return encryptedFilePluginSecretStore(stateRoot)
}
