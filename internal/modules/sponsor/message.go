package sponsor

import (
	"context"
	"strings"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	sponsorSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/sponsor"
	orderSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/sponsorafdianorder"
	systemLogSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
)

// Messages on the wall.
//
// The remark of an Afdian order is written to the maintainers, so the wall shows
// it only when an admin has released it. sponsors.message holds the newest remark
// and sponsors.public_message what the wall shows. The released text is a copy:
// an order that arrives later changes only the first of the two.

const (
	manualSponsorIDPrefix = "manual_"

	// ActionAdminUpdate is the audit entry of an admin who edited a sponsor.
	ActionAdminUpdate = "admin.sponsor.update"
)

// PublicMessage is what the wall shows for a sponsor. A row without a decision is
// one from before the two texts were separate. Its text is shown when only an
// admin can have written it, which is certain for a supporter entered by hand;
// decidePublicMessages finds out about the others.
func PublicMessage(row *postgresql.Sponsor) string {
	if row.PublicMessage == nil && strings.HasPrefix(row.ID, manualSponsorIDPrefix) {
		return stringPtrValue(row.Message)
	}
	return stringPtrValue(row.PublicMessage)
}

// IsOrderRemark reports whether text is the remark of an order of the sponsor, or
// the beginning of one: texts were cut to different lengths over time.
func IsOrderRemark(ctx context.Context, db *postgresql.Client, sponsorID, text string) (bool, error) {
	if text == "" {
		return false, nil
	}
	return db.SponsorAfdianOrder.Query().
		Where(orderSchema.SponsorIDEQ(sponsorID), orderSchema.RemarkHasPrefix(text)).
		Exist(ctx)
}

// decidePublicMessages settles the rows without a decision. It needs the complete
// order history: a text that is then the remark of no order, on a row that an
// admin has edited, was written by the admin for the wall and stays there. Every
// other text is hidden like a remark, also when no order of the supporter is known.
func decidePublicMessages(ctx context.Context, db *postgresql.Client) error {
	rows, err := db.Sponsor.Query().Where(sponsorSchema.PublicMessageIsNil(), sponsorSchema.AfdianUserIDNotNil()).All(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		text := strings.TrimSpace(stringPtrValue(row.Message))
		if text != "" {
			written, err := writtenByAdmin(ctx, db, row.ID, text)
			if err != nil {
				return err
			}
			if !written {
				text = ""
			}
		}
		// Neither an admin's decision nor a new remark may come in between.
		same := sponsorSchema.MessageIsNil()
		if row.Message != nil {
			same = sponsorSchema.MessageEQ(*row.Message)
		}
		if err := db.Sponsor.Update().
			Where(sponsorSchema.IDEQ(row.ID), sponsorSchema.PublicMessageIsNil(), same).
			SetPublicMessage(text).
			Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

func writtenByAdmin(ctx context.Context, db *postgresql.Client, sponsorID, text string) (bool, error) {
	if remark, err := IsOrderRemark(ctx, db, sponsorID, text); remark || err != nil {
		return false, err
	}
	if known, err := db.SponsorAfdianOrder.Query().Where(orderSchema.SponsorIDEQ(sponsorID)).Exist(ctx); !known || err != nil {
		return false, err
	}
	return db.SystemLog.Query().
		Where(systemLogSchema.ActionEQ(ActionAdminUpdate), systemLogSchema.TargetIDEQ(sponsorID), systemLogSchema.ResultEQ(systemLogSchema.ResultSuccess)).
		Exist(ctx)
}
