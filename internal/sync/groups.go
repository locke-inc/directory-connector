package sync

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	goldap "github.com/go-ldap/ldap/v3"
	"github.com/locke-inc/directory-connector/internal/ldap"
	"github.com/locke-inc/directory-connector/internal/scim"
	"github.com/locke-inc/directory-connector/internal/state"
	"github.com/rs/zerolog/log"
)

func (e *Engine) directoryGroups() ([]*ldap.ADGroup, error) {
	entries, err := e.ldap.SearchGroups(e.groupSearchBase(), e.syncCfg.GroupFilter)
	if err != nil {
		return nil, err
	}

	groups := make([]*ldap.ADGroup, 0, len(entries))
	for _, entry := range entries {
		group := ldap.ExtractGroup(entry, e.mapCfg.UserIDFormat)
		if e.groupIncluded(group) {
			if group.ObjectGUID == "" {
				return nil, fmt.Errorf("AD group %q has no valid objectGUID", group.CN)
			}
			groups = append(groups, group)
		}
	}
	return groups, nil
}

func (e *Engine) syncGroups(groups []*ldap.ADGroup) (created, updated int, err error) {
	for _, adGroup := range groups {
		existing, stateErr := e.store.GetGroup(adGroup.ObjectGUID)
		if stateErr != nil {
			err = errors.Join(err, stateErr)
			continue
		}

		if existing == nil {
			log.Info().Str("group", adGroup.CN).Msg("syncing new group to SCIM")
			if !e.dryRun {
				scimGroup, scimErr := e.scim.CreateGroup(&scim.SCIMGroup{
					DisplayName: adGroup.CN,
					ExternalID:  adGroup.ObjectGUID,
				})
				if scimErr != nil {
					log.Error().Err(scimErr).Str("group", adGroup.CN).Msg("SCIM group create failed")
					err = errors.Join(err, scimErr)
					continue
				}
				if stateErr := e.store.UpsertGroup(&state.SyncedGroup{
					ObjectGUID:  adGroup.ObjectGUID,
					CN:          adGroup.CN,
					Members:     "[]",
					SCIMGroupID: scimGroup.ID,
				}); stateErr != nil {
					err = errors.Join(err, stateErr)
					continue
				}
			}
			created++
		} else if existing.CN != adGroup.CN {
			log.Info().Str("group", adGroup.CN).Msg("group renamed")
			if !e.dryRun {
				if stateErr := e.store.UpsertGroup(&state.SyncedGroup{
					ObjectGUID:  adGroup.ObjectGUID,
					CN:          adGroup.CN,
					Members:     existing.Members,
					SCIMGroupID: existing.SCIMGroupID,
				}); stateErr != nil {
					err = errors.Join(err, stateErr)
					continue
				}
			}
			updated++
		}
	}

	return created, updated, err
}

// A full sync supplies its existing LDAP snapshot. An incremental sync loads
// the current group identities only when there are groups to reconcile.
func (e *Engine) syncMembership(result *Result, directoryGroups []*ldap.ADGroup) {
	groups, err := e.store.GetAllGroups()
	if err != nil {
		log.Error().Err(err).Msg("failed to load groups for membership sync")
		result.Errors++
		return
	}
	if len(groups) == 0 {
		return
	}
	if directoryGroups == nil {
		directoryGroups, err = e.directoryGroups()
		if err != nil {
			log.Error().Err(err).Msg("failed to read directory group identities")
			result.Errors++
			return
		}
	}
	groupDNs := make(map[string]*goldap.DN, len(directoryGroups))
	for _, group := range directoryGroups {
		dn, err := goldap.ParseDN(group.DistinguishedName)
		if err != nil || len(dn.RDNs) == 0 {
			log.Error().Err(err).Str("group", group.CN).Msg("invalid directory group DN")
			result.Errors++
			continue
		}
		groupDNs[group.ObjectGUID] = dn
	}
	allUsers, err := e.store.GetAllUsers()
	if err != nil {
		log.Error().Err(err).Msg("failed to load people for membership sync")
		result.Errors++
		return
	}
	for _, group := range groups {
		groupDN := groupDNs[group.ObjectGUID]
		if group.SCIMGroupID == "" || groupDN == nil {
			continue
		}
		members, err := state.ParseMemberOf(group.Members)
		if err != nil {
			log.Error().Err(err).Msg("invalid confirmed group membership")
			result.Errors++
			continue
		}
		confirmed := make(map[string]bool, len(members))
		for _, member := range members {
			confirmed[member] = true
		}
		desired := make(map[string]bool)
		valid := true
		for _, person := range allUsers {
			personGroups, err := state.ParseMemberOf(person.MemberOf)
			if err != nil {
				result.Errors++
				valid = false
				break
			}
			if person.Disabled {
				continue
			}
			for _, dn := range personGroups {
				if memberDN, err := goldap.ParseDN(dn); err == nil && groupDN.EqualFold(memberDN) {
					desired[person.Username] = true
					break
				}
			}
		}
		if !valid {
			continue
		}
		for person := range desired {
			if confirmed[person] {
				continue
			}
			if !e.dryRun {
				if err := e.scim.AddGroupMember(group.SCIMGroupID, person); err != nil {
					log.Error().Err(err).Str("group", group.CN).Msg("SCIM add member failed")
					result.Errors++
					continue
				}
			}
			confirmed[person] = true
		}
		// Iterate confirmed members, including people deleted from local state. A
		// failed removal must remain recorded so the next cycle retries it.
		for person := range confirmed {
			if desired[person] {
				continue
			}
			if !e.dryRun {
				if err := e.scim.RemoveGroupMember(group.SCIMGroupID, person); err != nil {
					log.Error().Err(err).Str("group", group.CN).Msg("SCIM remove member failed")
					result.Errors++
					continue
				}
			}
			delete(confirmed, person)
		}
		if !e.dryRun {
			members := make([]string, 0, len(confirmed))
			for person := range confirmed {
				members = append(members, person)
			}
			sort.Strings(members)
			group.Members = state.MemberOfJSON(members)
			if err := e.store.UpsertGroup(group); err != nil {
				log.Error().Err(err).Str("group", group.CN).Msg("failed to persist confirmed group membership")
				result.Errors++
			}
		}
	}
}

func (e *Engine) groupIncluded(group *ldap.ADGroup) bool {
	if len(e.syncCfg.GroupExclude) > 0 {
		for _, pattern := range e.syncCfg.GroupExclude {
			if groupMatchesPattern(group, pattern) {
				return false
			}
		}
	}

	if len(e.syncCfg.GroupInclude) > 0 {
		for _, pattern := range e.syncCfg.GroupInclude {
			if groupMatchesPattern(group, pattern) {
				return true
			}
		}
		return false
	}

	return true
}

// Keep existing full-DN/glob matching and also accept an exact common name,
// as used by customer configurations such as group_include: ["LockeUsers"].
func groupMatchesPattern(group *ldap.ADGroup, pattern string) bool {
	return matchDNPattern(group.DistinguishedName, pattern) || strings.EqualFold(group.CN, pattern)
}

func matchDNPattern(dn, pattern string) bool {
	if strings.Contains(pattern, "*") {
		matched, _ := filepath.Match(pattern, dn)
		return matched
	}
	return strings.EqualFold(dn, pattern)
}
