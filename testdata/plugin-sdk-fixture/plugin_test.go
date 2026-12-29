package fixture

import (
	"testing"

	"github.com/consize-oss/consize/pkg/plugin/contracttest"
)

func TestPublicPluginContract(t *testing.T) {
	contracttest.Test(t, contracttest.Suite{Plugin: &Plugin{}})
}
