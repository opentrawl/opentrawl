package mailparse

import (
	"strings"

	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
)

// EmailRecordParticipants names the sender and every person in the To and Cc
// headers of one archived email as a participant of their own.
func EmailRecordParticipants(senderDisplayName, senderEmailAddress, toHeader, ccHeader string) []*indexcontract.ArchiveRecordParticipant {
	var participants []*indexcontract.ArchiveRecordParticipant
	senderDisplayName, senderEmailAddress = strings.TrimSpace(senderDisplayName), strings.TrimSpace(senderEmailAddress)
	if senderDisplayName != "" || senderEmailAddress != "" {
		participants = append(participants, &indexcontract.ArchiveRecordParticipant{
			DisplayName:     senderDisplayName,
			AddressOrHandle: senderEmailAddress,
			ParticipantRole: "from",
		})
	}
	for _, recipient := range ParseEmailAddressList(toHeader) {
		participants = append(participants, emailRecipientParticipant(recipient, "to"))
	}
	for _, copiedRecipient := range ParseEmailAddressList(ccHeader) {
		participants = append(participants, emailRecipientParticipant(copiedRecipient, "cc"))
	}
	return participants
}

func emailRecipientParticipant(recipient EmailAddress, participantRole string) *indexcontract.ArchiveRecordParticipant {
	return &indexcontract.ArchiveRecordParticipant{
		DisplayName:     recipient.DisplayName,
		AddressOrHandle: string(recipient.NormalizedEmailAddress),
		ParticipantRole: participantRole,
	}
}
