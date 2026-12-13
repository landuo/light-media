package cookiecloud

import "crypto/md5"

func md5Sum(value string) [16]byte {
	return md5.Sum([]byte(value))
}
