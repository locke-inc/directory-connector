package sync

import (
	"github.com/locke-inc/directory-connector/internal/ldap"
	"github.com/rs/zerolog/log"
)

func (e *Engine) FullSync() (*Result, error) {
	result := &Result{}

	baseDN := e.userSearchBase()

	// Query all users matching filter
	entries, err := e.ldap.SearchUsers(baseDN, e.syncCfg.UserFilter, ldap.UserAttributes())
	if err != nil {
		e.store.SetLastError(err.Error())
		return nil, err
	}

	log.Info().Int("ad_users", len(entries)).Msg("full sync: queried all users")

	// Build set of current AD users by objectGUID
	adUserMap := make(map[string]*ldap.ADUser, len(entries))
	var maxUSN int64

	for _, entry := range entries {
		adUser := ldap.ExtractUser(entry, e.mapCfg.UserIDFormat)
		adUserMap[adUser.ObjectGUID] = adUser
		if adUser.USNChanged > maxUSN {
			maxUSN = adUser.USNChanged
		}
	}

	// Process all AD users (create or update)
	for _, adUser := range adUserMap {
		e.processUser(adUser, result)
	}

	// Detect deletions: users in state but not in AD
	stateUsers, err := e.store.GetAllUsers()
	if err != nil {
		log.Error().Err(err).Msg("failed to load state users for reconciliation")
		result.Errors++
	} else {
		for _, stateUser := range stateUsers {
			if _, exists := adUserMap[stateUser.ObjectGUID]; !exists {
				log.Info().Str("user", stateUser.Username).Msg("deleting user (not found in AD)")
				if !e.dryRun {
					if err := e.scim.DeleteUser(stateUser.Username); err != nil {
						log.Error().Err(err).Str("user", stateUser.Username).Msg("SCIM delete failed")
						result.Errors++
						continue
					}
					if err := e.store.DeleteUser(stateUser.ObjectGUID); err != nil {
						log.Error().Err(err).Msg("failed to remove deleted person from state")
						result.Errors++
						continue
					}
				}
				result.Deleted++
			}
		}
	}

	// Sync groups and membership
	directoryGroups, groupErr := e.directoryGroups()
	if groupErr != nil {
		log.Error().Err(groupErr).Msg("directory group search failed")
		result.Errors++
	} else {
		groupsCreated, _, groupErr := e.syncGroups(directoryGroups)
		if groupErr != nil {
			log.Error().Err(groupErr).Msg("group sync failed")
			result.Errors++
		}
		if groupsCreated > 0 {
			log.Info().Int("groups_created", groupsCreated).Msg("groups synced")
		}
		e.syncMembership(result, directoryGroups)
	}

	e.finishSync(result, maxUSN, true)

	return result, nil
}
