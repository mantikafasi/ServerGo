package modules

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/exp/slices"

	"server-go/common"
	"server-go/database"
	"server-go/database/schemas"

	discord_utils "server-go/modules/discord"
	"server-go/modules/github"

	"github.com/diamondburned/arikawa/v3/discord"
	"github.com/patrickmn/go-cache"
	"github.com/uptrace/bun"
)

type UR_RequestData struct {
	DiscordID  discord.Snowflake `json:"userid"`
	Token      string            `json:"token"`
	RepliesTo  int32             `json:"repliesto"`
	ReviewID   int32             `json:"reviewid"`
	Comment    string            `json:"comment"`
	ReviewType int               `json:"reviewtype"`
	Sender     struct {
		Username     string `json:"username"`
		ProfilePhoto string `json:"profile_photo"`
		DiscordID    string `json:"discord_id"`
	} `json:"sender"`
}

type ReportData struct {
	ReviewID int32  `json:"reviewid"`
	Token    string `json:"token"`
}

const (
	registrationBurstThreshold = 5
	registrationBurstWindow    = 10 * time.Minute
)

type Settings struct {
	bun.BaseModel `bun:"table:users"`

	DiscordID string `bun:"discord_id,type:numeric"`
	Opt       bool   `json:"opt" bun:"opted_out"`
}

type GetReviewsOptions struct {
	IncludeReviewsById string
	Limit              int
}

func GetReviews(requester *schemas.URUser, userID int64, offset int) ([]schemas.UserReview, int, error) {
	return GetReviewsWithOptions(requester, userID, offset, GetReviewsOptions{
		IncludeReviewsById: "",
		Limit:              51,
	})
}

// GetReviewsByReviewerAdmin returns every review authored by a user, including
// replies and reviews on opted-out profiles. It is intended solely for the
// protected moderation API.
func GetReviewsByReviewerAdmin(reviewerID int32, offset int, limit int) ([]schemas.UserReview, int, error) {
	reviews := []schemas.UserReview{}

	query := database.DB.NewSelect().
		Model(&reviews).
		Relation("User").
		Where("reviewer_id = ?", reviewerID).
		Order("id DESC").
		Offset(offset).
		Limit(limit)

	count, err := query.ScanAndCount(context.Background(), &reviews)
	if err != nil {
		return nil, 0, err
	}

	badgesMap, _ := GetBadgesMap()
	for i, review := range reviews {
		if review.User == nil {
			continue
		}
		reviews[i].Sender.DiscordID = review.User.DiscordID
		reviews[i].Sender.ProfilePhoto = review.User.AvatarURL
		reviews[i].Sender.Username = review.User.Username
		reviews[i].Sender.ID = review.User.ID
		reviews[i].Sender.Badges = getBadgesForUser(review.User, badgesMap)
		reviews[i].Reputation = &review.User.Reputation
		reviews[i].Timestamp = review.TimestampStr.Unix()
	}

	return reviews, count, nil
}

func GetReviewsWithOptions(requester *schemas.URUser, userID int64, offset int, options GetReviewsOptions) ([]schemas.UserReview, int, error) {
	var reviews []schemas.UserReview

	req := database.DB.NewSelect().
		Model(&reviews).
		Relation("User").
		Where("profile_id = ?", userID).
		Offset(offset).
		Limit(options.Limit)
	// TODO: REPLIES ARE ALWAYS NULL FIX
	// TODO: FIGURE OUT HOW TO RELATE REPLIES INTO USERS (BUN IS TERRIBLE)

	if requester == nil || !requester.IsAdmin() {
		req = req.Where("\"user\".\"opted_out\" = 'f'")
	}

	if options.IncludeReviewsById != "" {
		req = req.OrderExpr("reviewer_id = ? desc ,\"user\".discord_id = ? desc , id desc", options.IncludeReviewsById, options.IncludeReviewsById)
	} else {
		req = req.OrderExpr("id desc")
	}
	count, err := req.ScanAndCount(context.Background(), &reviews)
	if err != nil {
		return nil, 0, err
	}

	addReply := func(review *schemas.UserReview) {
		for i := range reviews {
			if review.RepliesTo == reviews[i].ID {
				if reviews[i].Replies == nil {
					reviews[i].Replies = []schemas.UserReview{}
				}
				reviews[i].Replies = append(reviews[i].Replies, *review)
			}
		}
	}

	badgesMap, _ := GetBadgesMap()
	for i, review := range reviews {
		if review.User != nil {
			if review.User.DiscordID == "1134864775000629298" {
				// troll
				reviews[i].Type = 3
			}

			reviews[i].Sender.DiscordID = review.User.DiscordID
			reviews[i].Sender.ProfilePhoto = review.User.AvatarURL
			reviews[i].Sender.Username = review.User.Username
			reviews[i].Sender.ID = review.User.ID
			reviews[i].Sender.Badges = getBadgesForUser(review.User, badgesMap)
			reviews[i].Reputation = &review.User.Reputation
		}
		reviews[i].Timestamp = review.TimestampStr.Unix()

		if review.RepliesTo != 0 {
			addReply(&reviews[i])
		}
	}

	n := 0
	for _, review := range reviews {
		if review.RepliesTo == 0 {
			reviews[n] = review
			n++
		}
	}
	reviews = reviews[:n]

	return reviews, count, nil
}

func GetDBUserViaDiscordID(discordID string) (*schemas.URUser, error) {
	var user schemas.URUser
	err := database.DB.NewSelect().Model(&user).Where("discord_id = ?", discordID).Limit(1).Scan(context.Background())

	if err != nil {
		if err.Error() == "sql: no rows in result set" { //SOMEONE TELL ME BETTER WAY TO DO THIS
			return nil, nil
		}
		return nil, err
	}

	return &user, nil
}

func SearchReviews(query string, token string) ([]schemas.UserReview, error) {
	var reviews []schemas.UserReview

	user, err := GetDBUserViaToken(token)

	if err != nil {
		return nil, err
	}
	if user.Type != 1 {
		return nil, errors.New("You are not allowed to use this route")
	}

	err = database.DB.NewSelect().Model(&reviews).Relation("User").Where("comment LIKE ?", "%"+query+"%").OrderExpr("ID DESC").Limit(100).Scan(context.Background(), &reviews)
	if err != nil {
		return nil, err
	}

	badgesMap, _ := GetBadgesMap()
	for i, review := range reviews {
		if review.User != nil {
			reviews[i].Sender.DiscordID = review.User.DiscordID
			reviews[i].Sender.ProfilePhoto = review.User.AvatarURL
			reviews[i].Sender.Username = review.User.Username
			reviews[i].Sender.ID = review.User.ID
			reviews[i].Sender.Badges = getBadgesForUser(review.User, badgesMap)
		}
		reviews[i].Timestamp = review.TimestampStr.Unix()
	}

	return reviews, nil
}

func AddReview(reviewer *schemas.URUser, review *schemas.UserReview) (string, error) {
	var err error

	query := database.DB.
		NewUpdate().
		Model(review).
		Where("profile_id = ?", review.ProfileID).
		Where("reviewer_id = ?", reviewer.ID).
		OmitZero()

	if review.RepliesTo != 0 {
		query = query.Where("replies_to = ?", review.RepliesTo)
	} else {
		query = query.Where("replies_to IS NULL")
	}

	res, err := query.Exec(context.Background())

	if err != nil {
		return common.UPDATE_FAILED, err
	}

	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return common.UPDATE_FAILED, err
	}
	if rowsAffected != 0 {
		return common.UPDATED, nil
	}

	_, err = database.DB.NewInsert().Model(review).Exec(context.Background())
	if err != nil {
		return common.ERROR, err
	}
	return common.ADDED, nil
}

func GetIDWithToken(token string) (id int32) {
	database.DB.
		NewSelect().
		Model((*schemas.URUser)(nil)).
		Column("id").
		Where("token = ? or token = ?", CalculateHash(token), token).
		Scan(context.Background(), &id)
	return
}

func GetDBUserViaTokenAndData(token string, data UR_RequestData) (user schemas.URUser, err error) {

	if token == common.Config.BotIntegrationToken {
		user, err := GetDBUserViaDiscordID(data.Sender.DiscordID)
		if err != nil {
			return schemas.URUser{}, err
			// todo sometime change retrun value to pointer
		}

		if user == nil {
			reviewer, err := CreateUserViaBot(data.Sender.DiscordID, data.Sender.Username, data.Sender.ProfilePhoto)
			if err != nil {
				return schemas.URUser{}, err
			}

			return reviewer, nil
		} else {
			return *user, nil
		}
	}

	err = database.DB.
		NewSelect().
		Model(&user).
		Where("token = ? or token = ?", token, CalculateHash(token)).
		Relation("BanInfo", func(sq *bun.SelectQuery) *bun.SelectQuery {
			// this does absolutely nothing but hoping that they will update bun this should work
			// https://github.com/uptrace/bun/issues/554
			return sq.JoinOn("join on ban_info.ban_end_date > now()").Order("ban_info.ban_end_date desc")
		}).
		Relation("Notification", func(sq *bun.SelectQuery) *bun.SelectQuery {
			return sq.JoinOn("join on notification.read = false").Order("notification.id desc")
		}).
		Scan(context.Background(), &user)

	if user.BanInfo != nil && user.BanInfo.BanEndDate.Before(time.Now()) {
		user.BanInfo = nil
	}

	if user.Notification != nil && user.Notification.Read {
		user.Notification = nil
	}

	if err != nil {
		fmt.Println(err.Error())
		return schemas.URUser{}, errors.New("Invalid Token")
	}

	// update last_online field so that we can check active users
	_, err = database.DB.NewUpdate().Model(&schemas.URUser{}).Set("last_online = ?", time.Now()).Where("id = ?", user.ID).Exec(context.Background())

	// err = database.DB.NewSelect().
	// 	Model(&user).
	// 	Join("LEFT OUTER JOIN user_bans AS ban_info").JoinOn("ban_info.discord_id = ur_user.discord_id AND ban_info.ban_end_date > now()").
	// 	Join("LEFT OUTER JOIN notifications AS notification").JoinOn("notification.user_id = ur_user.id AND notification.read = false").
	// 	Where("token = ? or token = ?", token, CalculateHash(token)).
	// 	Scan(context.Background(), &user)

	// var notification *schemas.Notification
	// var banInfo *schemas.ReviewDBBanLog

	// response := &struct {
	// 	*schemas.URUser
	// 	*schemas.ReviewDBBanLog
	// 	*schemas.Notification
	// }{
	// 	&user,
	// 	banInfo,
	// 	notification,
	// }

	// err = database.DB.NewRaw(
	// 	`SELECT users.id as id,users.discord_id as discord_id,* FROM users
	// 	LEFT OUTER JOIN user_bans b ON b.discord_id = users.discord_id and b.ban_end_date > now()
	// 	LEFT OUTER JOIN notifications n ON n.user_id = users.id and n.read = false
	// 	WHERE token = ? or token = ?`,
	// 	CalculateHash(token), token).Scan(context.Background(), response)

	// guh := database.DB.DB.QueryRowContext(context.Background(), `SELECT users.id as id,users.discord_id as discord_id,* FROM users
	// 	LEFT OUTER JOIN user_bans b ON b.discord_id = users.discord_id and b.ban_end_date > now()
	// 	LEFT OUTER JOIN notifications n ON n.user_id = users.id and n.read = false
	// 	WHERE token = ? or token = ?`, CalculateHash(token), token)

	// err = guh.Scan(&user, &banInfo, &notification)

	// user.Notification = notification
	// user.BanInfo = banInfo

	return user, err
}

func GetDBUserViaToken(token string) (user schemas.URUser, err error) {
	return GetDBUserViaTokenAndData(token, UR_RequestData{})
}

func GetReviewCountInLastHour(userID int32) (int, error) {
	//return 0, nil
	count, err := database.DB.
		NewSelect().Table("reviews").
		Where("reviewer_id = ? AND timestamp > now() - interval '1 hour'", userID).
		Count(context.Background())
	if err != nil {
		return 0, err
	}
	return count, nil
}

func AddUserReviewsUser(code string, clientmod string, authUrl string, ip string) (string, error) {
	//todo make this work exactly same as pyton version
	if authUrl == "" {
		authUrl = "/URauth"
	}
	discordToken, err := discord_utils.ExchangeCode(code, common.Config.Origin+authUrl)
	if err != nil {
		fmt.Println(err)
		return "", errors.New("Invalid Code")
	}

	discordUser, err := discord_utils.GetUser(discordToken.AccessToken)

	if err != nil {
		fmt.Println(err)
		return "", errors.New(common.ERROR)
	}

	if discordUser.CreatedAt().After(time.Now().Add(-time.Hour * 24 * 30)) {
		return "", errors.New("Your account is too new")
	}

	token := GenerateToken()
	createdAt := time.Now()

	user := &schemas.URUser{
		DiscordID:    discordUser.ID.String(),
		Token:        token,
		Username:     common.Ternary(discordUser.Discriminator == "0", discordUser.Username, discordUser.Username+"#"+discordUser.Discriminator),
		AvatarURL:    discordUser.AvatarURL(),
		Type:         0,
		ClientMods:   []string{clientmod},
		IpHash:       CalculateHash(ip),
		AccessToken:  discordToken.AccessToken,
		RefreshToken: discordToken.RefreshToken,
		LastOnline:   time.Now(),
		CreatedAt:    &createdAt,
	}

	if discordUser.Discriminator == "0" {
		user.Username = discordUser.Username
	}

	dbUser, err := GetDBUserViaDiscordID(discordUser.ID.String())

	if dbUser != nil {
		// banned users can still login to delete their own reviews, posting is blocked by filtering.ReviewDB
		if !strings.HasPrefix(dbUser.Token, "rdb.") {
			dbUser.Token = token
		}

		if !slices.Contains(dbUser.ClientMods, clientmod) {
			dbUser.ClientMods = append(dbUser.ClientMods, clientmod)
		}

		dbUser.AccessToken = discordToken.AccessToken
		dbUser.RefreshToken = discordToken.RefreshToken
		dbUser.Username = user.Username
		dbUser.AvatarURL = discordUser.AvatarURL()

		_, err = database.DB.NewUpdate().Where("id = ?", dbUser.ID).Model(dbUser).Exec(context.Background())
		if err != nil {
			return "", err
		}
		if err = DeleteManualOptOut(dbUser.DiscordID); err != nil {
			return "", err
		}

		return dbUser.Token, nil
	}

	_, err = database.DB.NewInsert().Model(user).Exec(context.Background())
	if err != nil {
		fmt.Println(err)
		return "An Error occurred", errors.New(common.ERROR)
	}
	if err = DeleteManualOptOut(user.DiscordID); err != nil {
		return "", err
	}
	go alertRegistrationBurst(user.IpHash)

	discord_utils.SendLoggerWebhook(discord_utils.WebhookData{
		Username:  discordUser.Username + "#" + discordUser.Discriminator,
		AvatarURL: discordUser.AvatarURL(),
		Content:   fmt.Sprintf("User <@%s> has been registered to ReviewDB from %s", discordUser.ID, clientmod),
	})

	return token, nil
}

func alertRegistrationBurst(ipHash string) {
	var users []schemas.URUser
	err := database.DB.NewSelect().
		Model(&users).
		Column("id", "discord_id", "username").
		Where("ip_hash = ?", ipHash).
		Where("created_at >= ?", time.Now().Add(-registrationBurstWindow)).
		OrderExpr("created_at DESC").
		Scan(context.Background())
	if err != nil || len(users) < registrationBurstThreshold {
		return
	}

	cacheKey := "registration-burst:" + ipHash
	if err := common.Cache.Add(cacheKey, true, registrationBurstWindow); err != nil {
		return
	}
	if err := discord_utils.SendRegistrationBurstWebhook(ipHash, users); err != nil {
		common.Cache.Delete(cacheKey)
		fmt.Println(err)
	}
}

// BanUsersAndDeleteReviewsByIPHash permanently bans standard users at an IP hash
// and deletes every review written by those accounts. Staff accounts are excluded.
func BanUsersAndDeleteReviewsByIPHash(ipHash string) (usersBanned int, reviewsDeleted int, err error) {
	if len(ipHash) != 64 {
		return 0, 0, errors.New("invalid IP hash")
	}

	tx, err := database.DB.BeginTx(context.Background(), nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()

	var userIDs []int32
	err = tx.NewSelect().
		Model((*schemas.URUser)(nil)).
		Column("id").
		Where("ip_hash = ?", ipHash).
		Where("type IN (?, ?)", schemas.UserTypeUser, schemas.UserTypeBanned).
		Scan(context.Background(), &userIDs)
	if err != nil {
		return 0, 0, err
	}
	if len(userIDs) == 0 {
		return 0, 0, tx.Commit()
	}

	deleteResult, err := tx.NewDelete().
		Model((*schemas.UserReview)(nil)).
		Where("reviewer_id IN (?)", bun.In(userIDs)).
		Exec(context.Background())
	if err != nil {
		return 0, 0, err
	}

	banResult, err := tx.NewUpdate().
		Model((*schemas.URUser)(nil)).
		Set("type = ?", schemas.UserTypeBanned).
		Where("id IN (?)", bun.In(userIDs)).
		Exec(context.Background())
	if err != nil {
		return 0, 0, err
	}

	deleted, err := deleteResult.RowsAffected()
	if err != nil {
		return 0, 0, err
	}
	banned, err := banResult.RowsAffected()
	if err != nil {
		return 0, 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, 0, err
	}
	return int(banned), int(deleted), nil
}

func GetReview(id int32) (rep schemas.UserReview, err error) {
	rep = schemas.UserReview{}
	err = database.DB.NewSelect().Model(&rep).Relation("User").Where("user_review.id = ?", id).Scan(context.Background(), &rep)
	if err != nil {
		return rep, err
	}

	if rep.User != nil {
		badgesMap, _ := GetBadgesMap()
		rep.Sender = schemas.Sender{}
		rep.Sender.DiscordID = rep.User.DiscordID
		rep.Sender.ProfilePhoto = rep.User.AvatarURL
		rep.Sender.Username = rep.User.Username
		rep.Sender.ID = rep.User.ID
		rep.Sender.Badges = getBadgesForUser(rep.User, badgesMap)
	}
	rep.Timestamp = rep.TimestampStr.Unix()

	return
}

func ReportReview(data UR_RequestData) error {

	user, err := GetDBUserViaTokenAndData(data.Token, data)
	if err != nil {
		return errors.New(common.INVALID_REVIEW)
	}

	if user.IsBanned() {
		return errors.New("You cant report reviews while banned")
	}

	reportCount, _ := GetReportCountInLastHour(user.ID)

	if reportCount > 20 {
		return errors.New("You are reporting too much")
	}

	count, _ := database.DB.NewSelect().Model(&schemas.ReviewReport{}).Where("review_id = ? AND reporter_id = ?", data.ReviewID, user.ID).Count(context.Background())
	if count > 0 {
		return errors.New("You have already reported this review")
	}

	review, err := GetReview(data.ReviewID)
	if err != nil {
		return errors.New("Invalid Review ID")
	}

	if review.Sender.DiscordID == user.DiscordID {
		return errors.New("You cant report your own reviews")
	}

	reportedUser, _ := GetDBUserViaID(review.ReviewerID)

	report := schemas.ReviewReport{
		ReviewID:   data.ReviewID,
		ReporterID: user.ID,
	}

	database.DB.NewInsert().Model(&report).Exec(context.Background())

	err = discord_utils.SendReportWebhook(&user, &review, &reportedUser, report.ID)

	if err != nil {
		println(err.Error())
	}

	return nil
}

func GetReports(offset int, limit int) (reports []schemas.ReviewReport, err error) {
	reports = []schemas.ReviewReport{}
	err = database.DB.NewSelect().
		Model(&reports).
		Relation("Reporter").
		Limit(limit).
		Offset(offset).
		Order("timestamp DESC").
		Order("id DESC").
		Scan(context.Background(), &reports)
	if err != nil {
		return reports, err
	}
	for i := range reports {
		review, reviewErr := GetReview(reports[i].ReviewID)
		if reviewErr != nil {
			if errors.Is(reviewErr, sql.ErrNoRows) {
				reports[i].Review = schemas.UserReview{ID: reports[i].ReviewID, Comment: "[This review was deleted]", Missing: true}
				continue
			}
			return reports, reviewErr
		}
		reports[i].Review = review
	}
	return
}

// DismissReports removes report records after a moderator has reviewed them.
// It deliberately leaves the referenced reviews untouched.
func DismissReports(reportIDs []int32) error {
	if len(reportIDs) == 0 {
		return errors.New("at least one report ID is required")
	}
	_, err := database.DB.NewDelete().
		Model((*schemas.ReviewReport)(nil)).
		Where("id IN (?)", bun.In(reportIDs)).
		Exec(context.Background())
	return err
}

// checks if user is admin **or** moderator
func IsUserAdminDC(discordid int64) bool {
	count, _ := database.DB.NewSelect().Model(&schemas.URUser{}).Where("discord_id = ? and (type = 1 or type = 2)", discordid).Count(context.Background())

	if count > 0 {
		return true
	}
	return false
}

func GetDBUserViaID(id int32) (user schemas.URUser, err error) {
	user = schemas.URUser{}
	err = database.DB.NewSelect().Model(&user).Where("ur_user.id = ?", id).Relation("BanInfo").Scan(context.Background(), &user)
	if user.BanInfo != nil && user.BanInfo.BanEndDate.Before(time.Now()) {
		user.BanInfo = nil
	}
	return
}

func DeleteReview(reviewID int32, token string) (err error) {
	data := UR_RequestData{
		ReviewID: reviewID,
		Token:    token,
	}
	return DeleteReviewWithData(data)
}

func DeleteReviewWithData(data UR_RequestData) (err error) {
	review, err := GetReview(data.ReviewID)
	if err != nil {
		fmt.Println(err.Error())
		return errors.New("Invalid Review ID")
	}

	user, err := GetDBUserViaTokenAndData(data.Token, data)

	if err != nil && data.Token != common.Config.AdminToken { // todo create a admin account on database and handle things that way
		println(err.Error())
		return errors.New("Invalid Token")
	}

	if (review.User.DiscordID == user.DiscordID) || user.IsAdmin() || data.Token == common.Config.AdminToken || user.DiscordID == strconv.FormatInt(review.ProfileID, 10) {
		LogAction("DELETE", review, user.ID)

		_, err = database.DB.NewDelete().Model(&review).Where("id = ?", data.ReviewID).Exec(context.Background())
		_, err = database.DB.NewDelete().Model(&review).Where("replies_to = ?", data.ReviewID).Exec(context.Background())
		return nil
	}
	return errors.New("You are not allowed to delete this review")
}

func GetBadgesOfUser(discordid string) []schemas.UserBadge {
	var user schemas.URUser
	err := database.DB.NewSelect().Model(&user).Column("discord_id", "type").Where("discord_id = ?", discordid).Limit(1).Scan(context.Background())
	if err != nil {
		return getBadgesFromMap(discordid)
	}

	return GetBadgesForUser(&user)
}

func GetBadgesForUser(user *schemas.URUser) []schemas.UserBadge {
	badgesMap, _ := GetBadgesMap()
	return getBadgesForUser(user, badgesMap)
}

func getBadgesForUser(user *schemas.URUser, badgesMap map[string][]schemas.UserBadge) []schemas.UserBadge {
	if user == nil {
		return []schemas.UserBadge{}
	}

	userBadges := append([]schemas.UserBadge{}, badgesMap[user.DiscordID]...)
	if user.Type == schemas.UserTypeBanned {
		userBadges = append(userBadges, bannedUserBadge(user.DiscordID))
	}
	return userBadges
}

func getBadgesFromMap(discordid string) []schemas.UserBadge {
	badgesMap, err := GetBadgesMap()
	if err != nil {
		return []schemas.UserBadge{}
	}

	return append([]schemas.UserBadge{}, badgesMap[discordid]...)
}

func GetAllBadges() (badges []schemas.UserBadge, err error) {

	cachedBadges, found := common.Cache.Get("badges")
	if found {
		badges = cachedBadges.([]schemas.UserBadge)
		return
	}

	badges = []schemas.UserBadge{}
	err = database.DB.NewSelect().Model(&badges).Scan(context.Background(), &badges)

	users := []schemas.URUser{}

	database.DB.NewSelect().Distinct().Model(&users).Column("discord_id", "type").Where("type = 1").Scan(context.Background(), &users)

	for _, user := range users {
		if user.Type == 1 {
			badges = append(badges, adminUserBadge(user.DiscordID))
		} else {
			badges = append(badges, bannedUserBadge(user.DiscordID))
		}

	}

	common.Cache.Set("badges", badges, cache.DefaultExpiration)
	return
}

func GetBadgesMap() (map[string][]schemas.UserBadge, error) {
	cachedBadgesMap, found := common.Cache.Get("badgesMap")
	if found {
		return cachedBadgesMap.(map[string][]schemas.UserBadge), nil
	}

	badges := []schemas.UserBadge{}
	if err := database.DB.NewSelect().Model(&badges).Scan(context.Background(), &badges); err != nil {
		return nil, err
	}

	users := []schemas.URUser{}
	if err := database.DB.NewSelect().Distinct().Model(&users).Column("discord_id", "type").Where("type = ?", 1).Scan(context.Background(), &users); err != nil {
		return nil, err
	}

	for _, user := range users {
		badges = append(badges, adminUserBadge(user.DiscordID))
	}

	badgesMap := make(map[string][]schemas.UserBadge)
	for _, badge := range badges {
		badgesMap[badge.TargetDiscordID] = append(badgesMap[badge.TargetDiscordID], badge)
	}

	common.Cache.Set("badgesMap", badgesMap, cache.DefaultExpiration)
	return badgesMap, nil
}

func adminUserBadge(discordid string) schemas.UserBadge {
	return schemas.UserBadge{
		TargetDiscordID: discordid,
		Name:            "Admin",
		Icon:            "https://cdn.discordapp.com/emojis/1040004306100826122.gif?size=128",
		RedirectURL:     "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		Description:     "This user is an admin of ReviewDB.",
	}
}

func bannedUserBadge(discordid string) schemas.UserBadge {
	return schemas.UserBadge{
		TargetDiscordID: discordid,
		Name:            "Banned",
		Icon:            "https://cdn.discordapp.com/emojis/399233923898540053.gif?size=128",
		RedirectURL:     "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		Description:     "This user is banned from ReviewDB.",
	}
}

func GetVencordBadges() error {
	//todo eta:never
	return nil
}

func GetURUserCount() (count int, err error) {
	return database.DB.NewSelect().Model(&schemas.URUser{}).Count(context.Background())
}

func GetReviewCount() (count int, err error) {
	return database.DB.NewSelect().Model(&schemas.UserReview{}).Count(context.Background())
}

func GetLastReviewID(userID string) int32 {
	review := schemas.UserReview{}

	err := database.DB.NewSelect().Model(&schemas.UserReview{}).Where("profile_id = ?", userID).Order("id DESC").Limit(1).Scan(context.Background(), &review)

	if err != nil {
		return 0
	}

	return review.ID
}

func BanUser(userToBan string, adminToken string, banDuration int32, review schemas.UserReview) error {
	user := schemas.URUser{}

	admin, _ := GetDBUserViaToken(adminToken)
	if adminToken != common.Config.AdminToken && !admin.IsAdmin() {
		return errors.New("You are not allowed to ban users")
	}

	/*
		AdminDiscordID := 0
		if token != common.Config.AdminToken {
			admin , _ := GetDBUserViaToken(token)
			AdminDiscordID = admin.DiscordID
		}
	*/

	database.DB.NewSelect().Model(&user).Where("discord_id = ?", userToBan).Scan(context.Background(), &user)

	if user.Type == 1 {
		return errors.New("You can't ban an admin")
	}

	if user.IsBanned() {
		return errors.New("This user is already banned")
	}

	if user.WarningCount >= 3 {
		_, err := database.DB.NewUpdate().Model(&schemas.URUser{}).Where("discord_id = ?", userToBan).Set("type = -1").Exec(context.Background())
		if err != nil {
			return err
		}
		return nil
	}

	var banData schemas.ReviewDBBanLog

	if review.ID != 0 {
		banData = schemas.ReviewDBBanLog{
			DiscordID:       userToBan,
			ReviewID:        review.ID,
			BanEndDate:      time.Now().AddDate(0, 0, int(banDuration)),
			ReviewContent:   review.Comment,
			ReviewTimestamp: review.TimestampStr,
		}

	} else {
		banData = schemas.ReviewDBBanLog{
			DiscordID:  userToBan,
			BanEndDate: time.Now().AddDate(0, 0, int(banDuration)),
		}
	}

	_, err := database.DB.NewInsert().Model(&banData).Exec(context.Background())
	if err != nil {
		return err
	}

	_, err = database.DB.NewUpdate().Model(&schemas.URUser{}).Where("discord_id = ?", userToBan).Set("ban_id = ?", banData.ID).Set("warning_count = warning_count + 1").Exec(context.Background())

	if err != nil {
		return err
	}

	SendNotification(&schemas.Notification{
		UserID: user.ID,
		Title:  "You have been banned from ReviewDB",
		Type:   schemas.NotificationTypeBan,
		Content: fmt.Sprintf(`
			You have been banned from ReviewDB %s

			**Offending Review:** %s

			Continued offenses will result in a permanent ban.
		`,
			common.Ternary(user.Type == schemas.UserTypeBanned, "permanently", "until <t:"+strconv.FormatInt(banData.BanEndDate.Unix(), 10)+":F>"),
			review.Comment,
		),
	})
	return nil
}

func GetAdmins() (users []string, err error) {
	users = []string{}
	userlist := []schemas.AdminUser{}

	err = database.DB.NewSelect().Distinct().Model(&schemas.AdminUser{}).Where("type = 1").Scan(context.Background(), &userlist)

	for _, user := range userlist {
		users = append(users, user.DiscordID)
	}
	return
}

func LogAction(action string, review schemas.UserReview, userid int32) {
	log := schemas.ActionLog{}

	log.UserID = review.ProfileID
	log.Action = action
	log.ReviewID = review.ID
	log.SenderUserID = review.ReviewerID
	log.Comment = review.Comment
	log.ActionUserID = userid

	_, err := database.DB.NewInsert().Model(&log).Exec(context.Background())
	if err != nil {
		fmt.Println(err)
	}
}

func CreateUserViaBot(discordid string, username string, profilePhoto string) (schemas.URUser, error) {
	user := schemas.URUser{}

	user.DiscordID = discordid
	user.Username = username
	user.Type = 0
	user.WarningCount = 0
	user.ClientMods = []string{"botintegration"}
	user.AvatarURL = profilePhoto
	user.Token = GenerateToken()

	_, err := database.DB.NewInsert().Model(&user).Exec(context.Background())
	if err != nil {
		println(err.Error())
		return schemas.URUser{}, errors.New("An Error Occured") //todo maybe convert this to pointer so we can return nil
	}
	if err = DeleteManualOptOut(user.DiscordID); err != nil {
		return schemas.URUser{}, err
	}

	discord_utils.SendLoggerWebhook(discord_utils.WebhookData{
		Username:  username,
		AvatarURL: profilePhoto,
		Content:   fmt.Sprintf("User <@%s> has been registered to ReviewDB from Bot integration", discordid),
	})

	return user, nil
}

func SetSettings(settings Settings) error {

	_, err := database.DB.NewUpdate().Model(&settings).Where("discord_id = ?", settings.DiscordID).Exec(context.Background())
	if err != nil {
		return err
	}
	return nil
}

func GetSettings(discordid string) (Settings, error) {
	settings := Settings{}

	err := database.DB.NewSelect().Model(&settings).Where("discord_id = ?", discordid).Limit(1).Scan(context.Background(), &settings)

	return settings, err
}

func GetOptedOutUsers() (users []string, err error) {

	f2, er2 := os.Open("out.json") //this is list of users who opted out of reviewdb
	if er2 != nil {
		fmt.Println(er2)
	}

	er2 = json.NewDecoder(f2).Decode(&users)

	f2.Close()

	userlist := []schemas.URUser{}

	err = database.DB.NewSelect().Model(&schemas.URUser{}).Where("opted_out = true").Scan(context.Background(), &userlist)
	if err != nil {
		return
	}

	for _, user := range userlist {
		users = append(users, user.DiscordID)
	}

	manualOptOuts := []schemas.ManualOptOut{}
	err = database.DB.NewSelect().Model(&manualOptOuts).Scan(context.Background(), &manualOptOuts)
	if err != nil {
		return
	}

	for _, optOut := range manualOptOuts {
		users = append(users, optOut.DiscordID)
	}

	return
}

func DeleteManualOptOut(discordID string) error {
	_, err := database.DB.NewDelete().
		Model((*schemas.ManualOptOut)(nil)).
		Where("discord_id = ?", discordID).
		Exec(context.Background())
	return err
}

func GetReportCountInLastHour(userID int32) (int, error) {
	count, err := database.DB.
		NewSelect().Table("reports").
		Where("reporter_id = ? AND timestamp > now() - interval '1 hour'", userID).
		Count(context.Background())
	if err != nil {
		return 0, err
	}
	return count, nil
}

func AppealBan(appeal schemas.ReviewDBAppeal, user *schemas.URUser) (err error) {
	_, err = database.DB.NewInsert().Model(&appeal).Exec(context.Background())

	if err == nil {
		discord_utils.SendAppealWebhook(&appeal, user)
	}

	return
}

func GetAppeal(id int32) (appeal schemas.ReviewDBAppeal, err error) {
	database.DB.NewSelect().Model(&appeal).Where("id = ?", id).Scan(context.Background(), &appeal)
	return
}

func AcceptAppeal(appeal *schemas.ReviewDBAppeal, userId int32) (err error) {
	_, err = database.DB.NewUpdate().Model(&schemas.URUser{}).Set("type = 0").Set("ban_id = NULL").Set("warning_count = GREATEST(0, warning_count - 1)").Where("id = ?", userId).Exec(context.Background())

	if err != nil {
		return
	}

	_, err = database.DB.NewUpdate().Model(appeal).Set("action_taken=true").Exec(context.Background())

	err = SendNotification(&schemas.Notification{
		UserID:  userId,
		Title:   "ReviewDB",
		Content: "You have been unbanned from ReviewDB",
	})

	return
}

func DenyAppeal(appeal *schemas.ReviewDBAppeal, denyText string) (err error) {

	database.DB.NewUpdate().Model(appeal).Set("action_taken=true").Exec(context.Background())

	return SendNotification(&schemas.Notification{
		UserID: appeal.UserID,
		Title:  "ReviewDB",
		Content: fmt.Sprintf(`
			Your appeal has been denied

			**Reason:** %s,

		`, denyText),
	})
}

func GetBlockedUsers(blocker *schemas.URUser) (users []schemas.BaseRDBUser, err error) {
	if blocker.BlockedUsers == nil {
		return []schemas.BaseRDBUser{}, nil
	}

	users = []schemas.BaseRDBUser{}
	err = database.DB.NewSelect().Model(&users).Where("discord_id IN (?)", bun.In(blocker.BlockedUsers)).Scan(context.Background(), &users)
	return
}

func BlockUser(blocker *schemas.URUser, discordID string) (err error) {
	if len(blocker.BlockedUsers) > 50 {
		return errors.New("You can block maximum 50 users")
	}

	_, err = database.DB.NewUpdate().Model(&schemas.URUser{}).Set("blocked_users = array_append(blocked_users, ?)", discordID).Where("id = ?", blocker.ID).Exec(context.Background())
	return
}

func UnblockUser(blocker *schemas.URUser, discordID string) (err error) {
	_, err = database.DB.NewUpdate().Model(&schemas.URUser{}).Set("blocked_users = array_remove(blocked_users, ?)", discordID).Where("id = ?", blocker.ID).Exec(context.Background())
	return
}

func LinkGithub(githubCode string, user *schemas.URUser) (err error) {
	token, err := github.ExchangeCode(githubCode)
	if err != nil {
		return
	}

	userInfo, err := github.GetUserInfo(token.AccessToken)

	if err != nil {
		return
	}

	tokenEntry := schemas.Oauth2Token{
		UserId:       user.ID,
		AccessToken:  token.AccessToken,
		RefreshToken: token.RefreshToken,
		Expiry:       token.Expiry,
		Provider:     "github",
		Username:     userInfo.Login,
		Avatar:       userInfo.AvatarURL,
		ProviderId:   userInfo.NodeID,
	}

	_, err = database.DB.NewInsert().Model(&tokenEntry).Exec(context.Background())

	return
}

func ResetToken(discordId string) (err error) {
	_, err = database.DB.NewUpdate().Model(&schemas.URUser{}).Set("token = ?", GenerateToken()).Where("discord_id = ?", discordId).Exec(context.Background())
	return
}

func GetUsersAdmin(query string, limit int, offset int, ip_hash string) (err error, users []schemas.ReviewDBUserFull) {

	dbQuery := database.DB.NewSelect().
		Model(&users).
		Where("username LIKE ?", "%"+query+"%").
		Limit(limit).
		Offset(offset).
		Relation("BanInfo", func(sq *bun.SelectQuery) *bun.SelectQuery {
			// this does absolutely nothing but hoping that they will update bun this should work
			// https://github.com/uptrace/bun/issues/554
			return sq.JoinOn("join on ban_info.ban_end_date > now()").Order("ban_info.ban_end_date desc")
		}).
		Relation("Notification", func(sq *bun.SelectQuery) *bun.SelectQuery {
			return sq.JoinOn("join on notification.read = false").Order("notification.id desc")
		})

	if ip_hash != "" {
		dbQuery = dbQuery.Where("ip_hash = ?", ip_hash)
	}

	err = dbQuery.Scan(context.Background(), &users)

	if &users == nil {
		users = []schemas.ReviewDBUserFull{}
	}

	return
}

func PatchUserAdmin(user schemas.ReviewDBUserFull) error {
	_, err := database.DB.NewUpdate().Model(&user).OmitZero().Exec(context.Background())
	return err
}

func GetUserAdmin(id string) (user schemas.ReviewDBUserFull, err error) {

	dbQuery := database.DB.NewSelect().Model(&user)

	if len(id) > 10 {
		dbQuery = dbQuery.Where("discord_id = ?", id)
	} else {
		dbQuery = dbQuery.Where("id = ?", id)
	}

	err = dbQuery.Scan(context.Background(), &user)

	return
}

func AddBadge(badge schemas.UserBadge) error {
	_, err := database.DB.NewInsert().Model(&badge).Exec(context.Background())
	common.Cache.Delete("badges")
	common.Cache.Delete("badgesMap")
	return err
}

func DeleteBadge(id string) error {
	_, err := database.DB.NewDelete().Model(&schemas.UserBadge{}).Where("id = ?", id).Exec(context.Background())
	common.Cache.Delete("badges")
	common.Cache.Delete("badgesMap")
	return err
}

type LeaderboardUser struct {
	bun.BaseModel   `bun:"table:users"`
	DiscordID       string `bun:"discord_id" json:"discord_id"`
	Username        string `bun:"username" json:"username"`
	Count           int    `bun:"count" json:"review_count"`
	AvatarURL       string `bun:"avatar_url" json:"avatar_url"`
	IdentityManaged bool   `bun:"-" json:"identity_managed"`
}

var userCacheRefreshMu sync.Mutex
var userCacheLastRefresh time.Time

type ReputationStats struct {
	DiscordID   string `bun:"discord_id" json:"discordID"`
	Username    string `bun:"username" json:"username,omitempty"`
	AvatarURL   string `bun:"avatar_url" json:"avatarURL,omitempty"`
	Reputation  int    `bun:"reputation" json:"reputation"`
	Upvotes     int    `bun:"upvotes" json:"upvotes,omitempty"`
	Downvotes   int    `bun:"downvotes" json:"downvotes,omitempty"`
	ReviewCount int    `bun:"review_count" json:"reviewCount"`
}

// readLeaderboard only reads local PostgreSQL data. Registered users always
// take precedence over the external identity cache; old or missing Discord
// identities remain placeholders until the background worker refreshes them.
func readLeaderboard() ([]LeaderboardUser, error) {
	leaderboard := []LeaderboardUser{}
	err := database.DB.NewSelect().TableExpr("user_cache AS c").
		ColumnExpr("c.discord_id::text AS discord_id").
		ColumnExpr("COALESCE(u.username, d.username, 'Unknown User') AS username").
		ColumnExpr("COALESCE(u.avatar_url, d.avatar_url, 'https://cdn.discordapp.com/embed/avatars/0.png') AS avatar_url").
		ColumnExpr("c.review_count AS count").
		Join("LEFT JOIN users AS u ON u.discord_id = c.discord_id").
		Join("LEFT JOIN discord_identity_cache AS d ON d.discord_id = c.discord_id AND NOT d.missing AND d.fetched_at >= ?", time.Now().Add(-discordIdentityStale)).
		Where("COALESCE(u.opted_out, false) = false").
		Where("NOT EXISTS (SELECT 1 FROM manual_opt_outs m WHERE m.discord_id = c.discord_id)").
		OrderExpr("c.rank ASC").
		Scan(context.Background(), &leaderboard)
	return leaderboard, err
}

func GetLeaderboard() ([]LeaderboardUser, error) {
	leaderboard, err := readLeaderboard()
	if err != nil {
		return nil, err
	}
	if len(leaderboard) == 0 {
		// Empty initial snapshot: rebuild ranks, but never query Discord
		// from a leaderboard HTTP request.
		if err = ensureUserCache(); err != nil {
			return nil, err
		}
		leaderboard, err = readLeaderboard()
		if err != nil {
			return nil, err
		}
	}
	// Include legacy opt-outs loaded from out.json, not just SQL opt-outs.
	visible := leaderboard[:0]
	for _, user := range leaderboard {
		if !common.IsOptedOut(user.DiscordID) {
			user.IdentityManaged = true
			visible = append(visible, user)
		}
	}
	return visible, nil
}

// Avoid repeated rank rebuilds for concurrent requests or a truly empty
// leaderboard. The periodic worker still refreshes the snapshot independently.
func ensureUserCache() error {
	userCacheRefreshMu.Lock()
	defer userCacheRefreshMu.Unlock()
	if !userCacheLastRefresh.IsZero() {
		return nil
	}
	return refreshUserCacheLocked()
}

// RefreshUserCache rebuilds the cached leaderboard data for reviewed users atomically.
func RefreshUserCache() error {
	userCacheRefreshMu.Lock()
	defer userCacheRefreshMu.Unlock()
	return refreshUserCacheLocked()
}

func refreshUserCacheLocked() error {

	var leaderboard []LeaderboardUser

	err := database.DB.NewSelect().
		ColumnExpr("r.profile_id::text AS discord_id").
		ColumnExpr("COALESCE(u.username, 'Unknown User') AS username").
		ColumnExpr("COALESCE(u.avatar_url, 'https://cdn.discordapp.com/embed/avatars/0.png') AS avatar_url").
		ColumnExpr("COUNT(r.id) AS count").
		TableExpr("reviews AS r").
		Join("LEFT JOIN users AS u ON u.discord_id = r.profile_id").
		// Type 0 is a user review; other types are server and integration reviews.
		Where("r.type = 0").
		Where("COALESCE(u.opted_out, false) = false").
		Where("NOT EXISTS (SELECT 1 FROM manual_opt_outs m WHERE m.discord_id = r.profile_id)").
		GroupExpr("r.profile_id, u.username, u.avatar_url").
		OrderExpr("count DESC, r.profile_id ASC").
		Limit(50).
		Scan(context.Background(), &leaderboard)
	if err != nil {
		return err
	}

	entries := make([]schemas.UserCacheEntry, len(leaderboard))
	refreshedAt := time.Now().UTC()
	for i, user := range leaderboard {
		entries[i] = schemas.UserCacheEntry{
			Rank:        i + 1,
			DiscordID:   user.DiscordID,
			Username:    user.Username,
			AvatarURL:   user.AvatarURL,
			ReviewCount: user.Count,
			RefreshedAt: refreshedAt,
		}
	}

	tx, err := database.DB.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err = tx.NewDelete().Model((*schemas.UserCacheEntry)(nil)).Where("TRUE").Exec(context.Background()); err != nil {
		return err
	}
	if len(entries) != 0 {
		if _, err = tx.NewInsert().Model(&entries).Exec(context.Background()); err != nil {
			return err
		}
	}
	if _, err = tx.NewRaw(`
		DELETE FROM discord_identity_cache d
		WHERE NOT EXISTS (SELECT 1 FROM user_cache c WHERE c.discord_id = d.discord_id)
			OR EXISTS (SELECT 1 FROM users u WHERE u.discord_id = d.discord_id)
			OR EXISTS (SELECT 1 FROM manual_opt_outs m WHERE m.discord_id = d.discord_id)
	`).Exec(context.Background()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	userCacheLastRefresh = time.Now()
	return nil
}

// StartUserCacheRefresher refreshes ranks once a day. Independently, the
// worker resolves missing/stale identities without delaying leaderboard GETs.
func StartUserCacheRefresher() {
	go func() {
		refreshRanks := func() {
			if err := RefreshUserCache(); err != nil {
				log.Printf("Leaderboard rank refresh failed: %v", err)
			}
		}
		refreshRanks()
		refreshLeaderboardIdentities()

		rankTicker := time.NewTicker(24 * time.Hour)
		identityTicker := time.NewTicker(time.Minute)
		defer rankTicker.Stop()
		defer identityTicker.Stop()
		for {
			select {
			case <-rankTicker.C:
				refreshRanks()
				refreshLeaderboardIdentities()
			case <-identityTicker.C:
				refreshLeaderboardIdentities()
			}
		}
	}()
}

func GetUserReputation(discordID string) (ReputationStats, error) {
	stats := ReputationStats{DiscordID: discordID}
	err := database.DB.NewSelect().
		TableExpr("users AS u").
		ColumnExpr("u.discord_id").
		ColumnExpr("u.username").
		ColumnExpr("u.avatar_url").
		ColumnExpr("u.reputation").
		ColumnExpr("COALESCE(COUNT(DISTINCT r.id), 0) AS review_count").
		Join("LEFT JOIN reviews AS r ON r.reviewer_id = u.id").
		Where("u.discord_id = ?", discordID).
		GroupExpr("u.id, u.discord_id, u.username, u.avatar_url, u.reputation").
		Limit(1).
		Scan(context.Background(), &stats)
	if errors.Is(err, sql.ErrNoRows) {
		return ReputationStats{DiscordID: discordID}, nil
	}
	return stats, err
}

func GetReputationLeaderboard() (leaderboard []ReputationStats, err error) {
	leaderboard = []ReputationStats{}
	err = database.DB.NewSelect().
		TableExpr("users AS u").
		ColumnExpr("u.discord_id").
		ColumnExpr("u.username").
		ColumnExpr("u.avatar_url").
		ColumnExpr("u.reputation").
		ColumnExpr("COUNT(DISTINCT r.id) AS review_count").
		Join("LEFT JOIN reviews AS r ON r.reviewer_id = u.id").
		GroupExpr("u.id, u.discord_id, u.username, u.avatar_url, u.reputation").
		OrderExpr("u.reputation DESC, review_count DESC").
		Limit(50).
		Scan(context.Background(), &leaderboard)
	return
}

func updateUserReputation(userID int32, delta int) error {
	_, err := database.DB.NewUpdate().
		TableExpr("users").
		Set("reputation = reputation + ?", delta).
		Where("id = ?", userID).
		Exec(context.Background())
	return err
}

func updateReviewScoreAndUserReputation(reviewID int32, reviewerID int32, delta int) error {
	_, err := database.DB.NewUpdate().
		TableExpr("reviews").
		Set("score = score + ?", delta).
		Where("id = ?", reviewID).
		Exec(context.Background())
	if err != nil {
		return err
	}

	return updateUserReputation(reviewerID, delta)
}

// VoteReview records an upvote (isUpvote=true) or downvote (isUpvote=false) for a review.
// The score column on the reviews table is updated atomically (+1 for upvote, -1 for downvote).
// Toggling from one vote direction to the other adds ±2 to the score.
// A user cannot vote on their own review and cannot vote the same direction twice.
func VoteReview(voter *schemas.URUser, reviewID int32, isUpvote bool) error {
	if voter.Type == schemas.UserTypeBanned {
		return errors.New("you cannot vote while banned")
	}

	review, err := GetReview(reviewID)
	if err != nil {
		return errors.New("invalid review ID")
	}

	if review.ReviewerID == voter.ID {
		return errors.New("you cannot vote on your own review")
	}

	// Check for an existing vote by this user on this review.
	existingVote := &schemas.ReviewVote{}
	err = database.DB.NewSelect().
		Model(existingVote).
		Where("review_id = ? AND voter_id = ?", reviewID, voter.ID).
		Limit(1).
		Scan(context.Background())

	if err != nil && err.Error() != "sql: no rows in result set" {
		return err
	}

	voteExists := err == nil

	if voteExists {
		if existingVote.IsUpvote == isUpvote {
			return errors.New("you have already voted in this direction")
		}
		// Toggle: flip the vote direction and adjust score by ±2.
		_, err = database.DB.NewUpdate().
			Model(existingVote).
			Set("is_upvote = ?", isUpvote).
			Where("id = ?", existingVote.ID).
			Exec(context.Background())
		if err != nil {
			return err
		}

		delta := 2
		if !isUpvote {
			delta = -2
		}
		return updateReviewScoreAndUserReputation(reviewID, review.ReviewerID, delta)
	}

	// New vote: insert and adjust score by ±1.
	newVote := &schemas.ReviewVote{
		ReviewID: reviewID,
		VoterID:  voter.ID,
		IsUpvote: isUpvote,
	}
	_, err = database.DB.NewInsert().Model(newVote).Exec(context.Background())
	if err != nil {
		return err
	}

	delta := 1
	if !isUpvote {
		delta = -1
	}
	return updateReviewScoreAndUserReputation(reviewID, review.ReviewerID, delta)
}

// DeleteReviewVote removes the voter's vote from a review and adjusts the review score.
func DeleteReviewVote(voter *schemas.URUser, reviewID int32) error {
	review, err := GetReview(reviewID)
	if err != nil {
		return errors.New("invalid review ID")
	}

	if review.ReviewerID == voter.ID {
		return errors.New("you cannot vote on your own review")
	}

	existingVote := &schemas.ReviewVote{}
	err = database.DB.NewSelect().
		Model(existingVote).
		Where("review_id = ? AND voter_id = ?", reviewID, voter.ID).
		Limit(1).
		Scan(context.Background())
	if err != nil {
		if err.Error() == "sql: no rows in result set" {
			return errors.New("you have not voted on this review")
		}
		return err
	}

	_, err = database.DB.NewDelete().
		Model(existingVote).
		Where("id = ?", existingVote.ID).
		Exec(context.Background())
	if err != nil {
		return err
	}

	delta := -1
	if !existingVote.IsUpvote {
		delta = 1
	}
	return updateReviewScoreAndUserReputation(reviewID, review.ReviewerID, delta)
}

func GetReviewVotesOnUser(voter *schemas.URUser, profileID int64) ([]schemas.ReviewVote, error) {
	votes := []schemas.ReviewVote{}
	err := database.DB.NewSelect().
		Model(&votes).
		Join("JOIN reviews AS r ON r.id = review_vote.review_id").
		Where("r.profile_id = ?", profileID).
		Where("review_vote.voter_id = ?", voter.ID).
		OrderExpr("review_vote.review_id DESC").
		Scan(context.Background())
	return votes, err
}

// GetUserRating returns the net vote score (sum of all review scores) for a given Discord user.
func GetUserRating(discordID string) (int, error) {
	var rating int
	err := database.DB.NewSelect().
		TableExpr("reviews").
		ColumnExpr("COALESCE(SUM(score), 0)").
		Where("profile_id = ?", discordID).
		Scan(context.Background(), &rating)
	return rating, err
}
